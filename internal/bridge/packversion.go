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
	"encoding/binary"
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
// server's version when it is the first content seen of key, under servedPackVersion otherwise.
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
	if first != hex.EncodeToString(sum[:]) {
		v := servedPackVersion(version, sum)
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

// servedPackVersion is the version a pack changed under version (major.minor.patch) is served
// under: the same major and minor and a patch of its own made from its content (sum). The game keeps
// each part of a version in 16 bits (a patch above 65535 fails the join with "Block" before the pack
// screen), so the patch goes above the server's in what is left of that: 50000-65535 for a server
// patch below 50000. "" when version is not three numbers or has no room left.
func servedPackVersion(version string, sum [32]byte) string {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return ""
	}
	var v [3]uint64
	for i, s := range parts {
		x, err := strconv.ParseUint(s, 10, 16)
		if err != nil {
			return ""
		}
		v[i] = x
	}
	h := uint64(binary.BigEndian.Uint32(sum[:4]))
	low := uint64(50000)
	if v[2] >= low {
		low = v[2] + 1
	}
	if low > 65535 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], low+h%(65536-low))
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
