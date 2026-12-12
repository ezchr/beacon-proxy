package bridge

// A Bedrock client keeps every server pack it downloaded, keyed on uuid + version, and never
// downloads a uuid + version it has again. A server that changes a pack without raising its version
// (redeployed with the old manifest) leaves every client that has the old copy on it: the players
// then play the new server with the old textures, UI and entity definitions. Beacon notes the
// content of the first copy of each uuid_version it downloads (packs/first.json); a later copy with
// other content is served under a version of its own, written into its manifest too, so clients
// download it like a new version. Content the same as the first copy goes back to the server's
// version.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (n *Network) firstPackPath() string { return filepath.Join(n.Dir, "packs", "first.json") }

// storePack keeps the server zip data as the pack of key (uuid_version), served under the
// server's version when it is the first content seen of key, under a version of its own otherwise (allocServedVersion).
// n.mu held.
func (n *Network) storePack(key string, data []byte) *cachedPack {
	if n.firstPack == nil {
		n.firstPack = map[string]string{}
		if b, err := os.ReadFile(n.firstPackPath()); err == nil {
			_ = json.Unmarshal(b, &n.firstPack)
		}
	}
	sum := sha256.Sum256(data)
	p := &cachedPack{data: data, hash: sum[:], srv: sum}
	first, ok := n.firstPack[key]
	if !ok {
		first = hex.EncodeToString(sum[:])
		n.firstPack[key] = first
		if n.Dir != "" {
			if b, err := json.MarshalIndent(n.firstPack, "", " "); err == nil {
				tmp := n.firstPackPath() + ".tmp"
				_ = os.MkdirAll(filepath.Dir(tmp), 0o755)
				if os.WriteFile(tmp, b, 0o644) == nil {
					_ = os.Rename(tmp, n.firstPackPath())
				}
			}
		}
	}
	uuid, version, _ := strings.Cut(key, "_")
	if first != hex.EncodeToString(sum[:]) || n.servedElsewhere(uuid, version, sum) {
		v := n.allocServedVersion(uuid, version, sum)
		d, err := withManifestVersion(data, v)
		if v == "" || err != nil {
			n.Log.Warn("network: a resource pack changed under the same version and cannot be given a version of its own: clients that have the old copy keep it", "pack", key, "err", err)
		} else {
			h := sha256.Sum256(d)
			p.data, p.hash, p.served = d, h[:], v
		}
	}
	n.packToDisk(key, p)
	if old := n.packs[key]; old != nil && old.served != "" {
		delete(n.served, uuid+"_"+old.served)
	}
	n.packs[key] = p
	if p.served != "" {
		if n.served == nil {
			n.served = map[string]*cachedPack{}
		}
		n.served[uuid+"_"+p.served] = p
	}
	return p
}

// servedKey is the key clients know the pack of key by.
func (p *cachedPack) servedKey(key string) string {
	if p == nil || p.served == "" {
		return key
	}
	uuid, _, _ := strings.Cut(key, "_")
	return uuid + "_" + p.served
}

func (n *Network) servedVersionsPath() string { return filepath.Join(n.Dir, "packs", "served.json") }

// loadServedVersions reads which version each changed content of each uuid_version was served
// under (packs/served.json: key -> sha256 hex -> version). n.mu held.
func (n *Network) loadServedVersions() {
	if n.servedVer != nil {
		return
	}
	n.servedVer = map[string]map[string]string{}
	if n.Dir == "" {
		return
	}
	if b, err := os.ReadFile(n.servedVersionsPath()); err == nil {
		_ = json.Unmarshal(b, &n.servedVer)
	}
}

func (n *Network) saveServedVersions() {
	if n.Dir == "" {
		return
	}
	b, err := json.MarshalIndent(n.servedVer, "", " ")
	if err != nil {
		return
	}
	tmp := n.servedVersionsPath() + ".tmp"
	_ = os.MkdirAll(filepath.Dir(tmp), 0o755)
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, n.servedVersionsPath())
	}
}

// servedElsewhere reports whether version of uuid was already given by Beacon to other content
// (a pack changed under an older version and served as this one): a server that later releases
// that version for real must not reuse it, or clients holding Beacon's copy would never download
// the server's. n.mu held.
func (n *Network) servedElsewhere(uuid, version string, sum [32]byte) bool {
	n.loadServedVersions()
	h := hex.EncodeToString(sum[:])
	for key, byHash := range n.servedVer {
		if !strings.HasPrefix(key, uuid+"_") {
			continue
		}
		for hash, v := range byHash {
			if v == version && hash != h {
				return true
			}
		}
	}
	return false
}

// allocServedVersion is the version a pack whose content changed under version is served under:
// the next patch up from version that no copy of uuid has used (the server's own versions and
// Beacon's earlier ones), kept per content so the same content keeps its number across restarts.
// "" when version is not three numbers or the patch would pass 65535 (the game keeps each part in
// 16 bits). n.mu held.
func (n *Network) allocServedVersion(uuid, version string, sum [32]byte) string {
	n.loadServedVersions()
	key := uuid + "_" + version
	h := hex.EncodeToString(sum[:])
	if v := n.servedVer[key][h]; v != "" {
		return v
	}
	var a, b, c int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &a, &b, &c); err != nil || strconv.Itoa(a)+"."+strconv.Itoa(b)+"."+strconv.Itoa(c) != version {
		return ""
	}
	used := map[string]bool{}
	for k := range n.firstPack {
		if u, v, ok := strings.Cut(k, "_"); ok && u == uuid {
			used[v] = true
		}
	}
	for k := range n.packs {
		if u, v, ok := strings.Cut(k, "_"); ok && u == uuid {
			used[v] = true
		}
	}
	for k, byHash := range n.servedVer {
		if strings.HasPrefix(k, uuid+"_") {
			for _, v := range byHash {
				used[v] = true
			}
		}
	}
	for p := c + 1; p <= 65535; p++ {
		v := fmt.Sprintf("%d.%d.%d", a, b, p)
		if used[v] {
			continue
		}
		if n.servedVer[key] == nil {
			n.servedVer[key] = map[string]string{}
		}
		n.servedVer[key][h] = v
		n.saveServedVersions()
		return v
	}
	return ""
}

// withManifestVersion is the pack zip data with version (a.b.c) as the version of its manifest's
// header and modules. The client files a downloaded pack under its manifest's uuid and version, so
// they have to match what the pack list says. Every other file is copied as it is.
func withManifestVersion(data []byte, version string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var manifest *zip.File
	for _, f := range zr.File {
		if path.Base(f.Name) != "manifest.json" {
			continue
		}
		if manifest == nil || strings.Count(f.Name, "/") < strings.Count(manifest.Name, "/") {
			manifest = f
		}
	}
	if manifest == nil {
		return nil, fmt.Errorf("no manifest.json")
	}
	r, err := manifest.Open()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &m); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	var nums [3]int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &nums[0], &nums[1], &nums[2]); err != nil {
		return nil, err
	}
	set := func(obj map[string]any) {
		if _, isString := obj["version"].(string); isString {
			obj["version"] = version
		} else {
			obj["version"] = []int{nums[0], nums[1], nums[2]}
		}
	}
	header, ok := m["header"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("manifest.json has no header")
	}
	set(header)
	if mods, ok := m["modules"].([]any); ok {
		for _, mod := range mods {
			if mm, ok := mod.(map[string]any); ok {
				set(mm)
			}
		}
	}
	newManifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, f := range zr.File {
		if f != manifest {
			if err := zw.Copy(f); err != nil {
				return nil, err
			}
			continue
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(newManifest); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// sameContent reports whether payload holds the content recorded for server (Network.record's
// check, without recording anything).
func (n *Network) sameContent(server string, id uint32, payload []byte) bool {
	file, ok := contentFiles[id]
	if !ok {
		return true
	}
	sum := sha256.Sum256(payload)
	n.mu.Lock()
	seen, ok := n.seen[server+"/"+file]
	n.mu.Unlock()
	if ok {
		return seen.sum == sum || seen.print == fingerprint(id, payload)
	}
	old, err := os.ReadFile(filepath.Join(n.Dir, server, file))
	if err != nil {
		return false
	}
	return sha256.Sum256(old) == sum || fingerprint(id, old) == fingerprint(id, payload)
}

// packToDisk moves p's bytes into a file of the data folder: the server's own packs/<key>.zip when
// clients get it unchanged, else packs/served/<sha256>.zip. Clients' chunks are then read from it
// (cachedPack.chunk). Without a data folder, or when the file
// cannot be written, p keeps them in memory.
func (n *Network) packToDisk(key string, p *cachedPack) {
	if n.Dir == "" || p.data == nil {
		return
	}
	// The server's own zip, packs/<key>.zip, when clients get it unchanged: no second copy.
	if p.served == "" {
		own := filepath.Join(n.Dir, "packs", key+".zip")
		if st, err := os.Stat(own); err == nil && st.Size() == int64(len(p.data)) {
			if b, err := os.ReadFile(own); err == nil && sha256.Sum256(b) == p.srv {
				if f, err := os.Open(own); err == nil {
					p.f, p.size, p.data = f, len(p.data), nil
					return
				}
			}
		}
	}
	dir := filepath.Join(n.Dir, "packs", "served")
	path := filepath.Join(dir, hex.EncodeToString(p.hash)+".zip")
	if st, err := os.Stat(path); err != nil || st.Size() != int64(len(p.data)) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, p.data, 0o644); err != nil {
			return
		}
		if err := os.Rename(tmp, path); err != nil {
			return
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	p.f, p.size, p.data = f, len(p.data), nil
}

// length is the size of the pack clients get.
func (p *cachedPack) length() int {
	if p.f != nil {
		return p.size
	}
	return len(p.data)
}

// chunk is the pack's bytes from off up to end (end <= length()).
func (p *cachedPack) chunk(off, end int) ([]byte, error) {
	if p.f == nil {
		return p.data[off:end], nil
	}
	b := make([]byte, end-off)
	if _, err := p.f.ReadAt(b, int64(off)); err != nil {
		return nil, err
	}
	return b, nil
}
