package bridge

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// testPackZip is a pack zip whose manifest has version and whose texture holds colour.
func testPackZip(t *testing.T, version []int, colour string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	m, _ := json.Marshal(map[string]any{"format_version": 2,
		"header":  map[string]any{"name": "t", "uuid": kitsPack.String(), "version": version},
		"modules": []any{map[string]any{"type": "resources", "uuid": oldPack.String(), "version": version}}})
	for _, e := range []struct {
		name string
		data []byte
	}{{"manifest.json", m}, {"textures/blocks/dirt.png", []byte(colour)}} {
		name, data := e.name, e.data
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(data)
	}
	_ = w.Close()
	return buf.Bytes()
}

// zipManifestVersion reads the header version of a pack zip's manifest.
func zipManifestVersion(t *testing.T, data []byte) []any {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == "manifest.json" {
			r, _ := f.Open()
			b, _ := io.ReadAll(r)
			var m struct{ Header struct{ Version []any } }
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			return m.Header.Version
		}
	}
	t.Fatal("no manifest")
	return nil
}

// A pack changed under the same version is served under a version of its own, in the list, the
// stack, the download and its manifest, so a client with the old copy downloads it; the first content
// keeps the server's version.
func TestSameVersionPackChangeGetsItsOwnVersion(t *testing.T) {
	n := packsNetwork(t)
	n.Dir = t.TempDir()
	key := kitsPack.String() + "_1.0.0"
	n.content["kits"].PackStack = nil
	n.mu.Lock()
	p1 := n.storePack(key, testPackZip(t, []int{1, 0, 0}, "red"))
	n.mu.Unlock()
	if p1.served != "" {
		t.Fatalf("first content served as %q", p1.served)
	}
	u := unionPacks(t, n, "")
	if v := u.packsInfo.TexturePacks[0].Version; v != "1.0.0" {
		t.Fatalf("first content listed as %q", v)
	}

	n.mu.Lock()
	p2 := n.storePack(key, testPackZip(t, []int{1, 0, 0}, "blue"))
	n.contentGen++
	n.mu.Unlock()
	if p2.served == "" || p2.served == "1.0.0" {
		t.Fatalf("changed content served as %q", p2.served)
	}
	p2data, err := p2.chunk(0, p2.length())
	if err != nil {
		t.Fatal(err)
	}
	if got := zipManifestVersion(t, p2data); len(got) != 3 || got[0].(float64) != 1 || got[1].(float64) != 0 || got[2].(float64) != 1 || p2.served != "1.0.1" {
		t.Fatalf("manifest version %v, served %s", got, p2.served)
	}
	u = unionPacks(t, n, "")
	var listed string
	for _, tp := range u.packsInfo.TexturePacks {
		if tp.UUID == kitsPack {
			listed = tp.Version
			if tp.Size != uint64(p2.length()) {
				t.Fatalf("size %d, served zip %d", tp.Size, p2.length())
			}
		}
	}
	if listed != p2.served {
		t.Fatalf("listed %q, want %q", listed, p2.served)
	}
	for _, st := range u.packStack.TexturePacks {
		if st.UUID == kitsPack.String() && st.Version != p2.served {
			t.Fatalf("stack %q, want %q", st.Version, p2.served)
		}
	}
	if n.pack(kitsPack.String()+"_"+p2.served) != p2 {
		t.Fatal("the served key does not give the pack")
	}

	// Back to the first content: the server's version again, and the same after a restart.
	n.mu.Lock()
	p3 := n.storePack(key, testPackZip(t, []int{1, 0, 0}, "red"))
	n.mu.Unlock()
	if p3.served != "" {
		t.Fatalf("first content again served as %q", p3.served)
	}
	n2 := packsNetwork(t)
	n2.Dir = n.Dir
	n2.mu.Lock()
	p4 := n2.storePack(key, testPackZip(t, []int{1, 0, 0}, "blue"))
	n2.mu.Unlock()
	if p4.served != p2.served {
		t.Fatalf("after a restart served as %q, want %q", p4.served, p2.served)
	}
}

// The stack names the version the list gives, even when the server's stack was read at another
// time (a new list with the old stack) or names another version.
func TestStackFollowsTheList(t *testing.T) {
	n := packsNetwork(t)
	n.content["kits"].PacksInfo.TexturePacks[0].Version = "1.0.1"
	n.packs[kitsPack.String()+"_1.0.1"] = &cachedPack{data: []byte{2}}
	n.content["kits"].PackStack = stackOf(kitsPack.String(), "1.0.0")
	u := unionPacks(t, n, "")
	for _, st := range u.packStack.TexturePacks {
		if st.UUID == kitsPack.String() && st.Version != "1.0.1" {
			t.Fatalf("stack names %s, the list 1.0.1", st.Version)
		}
	}
}

// A pack change on one server sends a player to join again only on the way to that server, and
// once: after the join again (the client has the union's packs) nothing is outdated.
func TestUpFrontPackChangeOnlyForItsServer(t *testing.T) {
	n := packsNetwork(t)
	if err := n.setLive([]ServerConfig{{Name: "kits"}, {Name: "pvp"}, {Name: "lulu", PacksOnJoin: true}}, []string{"kits"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	n.content["pvp"] = &serverContent{StartGame: n.content["kits"].StartGame, Items: n.content["kits"].Items,
		PacksInfo: infoOf(oldPack, "2.0.0")}
	n.packs[oldPack.String()+"_2.0.0"] = &cachedPack{data: []byte{5}}
	s, _ := packsSession(n, "222", "")
	s.packKeys = packKeys(unionPacks(t, n, "").packsInfo)
	for _, srv := range []string{"kits", "pvp", "lulu"} {
		if s.packsOutdated(*n.server(srv)) {
			t.Fatalf("%s outdated before any change", srv)
		}
	}
	// pvp's pack goes to 2.0.1 (not downloaded yet: nothing to join again for).
	n.content["pvp"].PacksInfo = infoOf(oldPack, "2.0.1")
	n.contentGen++
	if s.packsOutdated(*n.server("pvp")) {
		t.Fatal("outdated for a pack the relay has not got: joining again would not give it")
	}
	n.packs[oldPack.String()+"_2.0.1"] = &cachedPack{data: []byte{6}}
	n.contentGen++
	if !s.packsOutdated(*n.server("pvp")) {
		t.Fatal("pvp's new pack not seen")
	}
	if s.packsOutdated(*n.server("kits")) || s.packsChanged("lulu") {
		t.Fatal("pvp's change counts on other servers")
	}
	s.packKeys = packKeys(unionPacks(t, n, "").packsInfo) // joined again
	if s.packsOutdated(*n.server("pvp")) {
		t.Fatal("still outdated after joining again")
	}
}

// keep-player-packs keeps the players' own packs on (the stack's flag) while the download stays
// required (the list's flag), and only where the server's packs go.
func TestKeepPlayerPacks(t *testing.T) {
	n := packsNetwork(t)
	n.content["kits"].PacksInfo.ResourcePackRequired = true
	n.content["lulu"].PacksInfo.ResourcePackRequired = true
	servers := []ServerConfig{{Name: "kits", KeepPlayerPacks: true}, {Name: "lulu", PacksOnJoin: true}}
	if err := n.setLive(servers, []string{"kits"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	u := unionPacks(t, n, "")
	if !u.packsInfo.ResourcePackRequired || u.packStack.TexturePackRequired {
		t.Fatalf("kits keeps player packs: must accept %v, player packs off %v", u.packsInfo.ResourcePackRequired, u.packStack.TexturePackRequired)
	}
	if u := unionPacks(t, n, "lulu"); !u.packStack.TexturePackRequired {
		t.Fatal("a join for lulu (which requires its packs and does not keep player packs) keeps them on")
	}
	servers[1].KeepPlayerPacks = true
	_ = n.setLive(servers, []string{"kits"}, nil, nil)
	if u := unionPacks(t, n, "lulu"); u.packStack.TexturePackRequired || !u.packsInfo.ResourcePackRequired {
		t.Fatal("both keep player packs: the stack must not turn them off, the download stays required")
	}
	n.content["kits"].PacksInfo.ResourcePackRequired = false
	servers[0].KeepPlayerPacks, servers[1].KeepPlayerPacks = false, false
	_ = n.setLive(servers, []string{"kits"}, nil, nil)
	if u := unionPacks(t, n, ""); u.packStack.TexturePackRequired || u.packsInfo.ResourcePackRequired {
		t.Fatal("no server requires its packs: nothing is required or turned off")
	}
}

func infoOf(id uuid.UUID, version string) *packet.ResourcePacksInfo {
	return &packet.ResourcePacksInfo{TexturePacks: []protocol.TexturePackInfo{{UUID: id, Version: version}}}
}

func stackOf(id, version string) *packet.ResourcePackStack {
	return &packet.ResourcePackStack{TexturePacks: []protocol.StackResourcePack{{UUID: id, Version: version}}}
}

// A server that requires packs but lists none turns nobody's own packs off.
func TestRequiredWithoutPacksKeepsPlayerPacks(t *testing.T) {
	n := packsNetwork(t)
	n.content["kits"].PacksInfo.ResourcePackRequired = true
	n.content["old"].PacksInfo = &packet.ResourcePacksInfo{ResourcePackRequired: true}
	servers := []ServerConfig{{Name: "old"}, {Name: "kits", KeepPlayerPacks: true}}
	if err := n.setLive(servers, []string{"old"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if u := unionPacks(t, n, ""); u.packStack.TexturePackRequired {
		t.Fatal("a server with no packs turned the player's packs off")
	}
}

// Bumps are whole steps: a change under 1.0.0 is served as 1.0.1, the next one as 1.0.2. When the
// server later releases 1.0.1 for real with other content, that is not served as 1.0.1 (clients
// holding Beacon's 1.0.1 would never download it) but as the next free number.
func TestServedVersionsAreWholeStepsAndAvoidServerVersions(t *testing.T) {
	n := packsNetwork(t)
	n.Dir = t.TempDir()
	u := kitsPack.String()
	n.mu.Lock()
	defer n.mu.Unlock()
	if p := n.storePack(u+"_1.0.0", testPackZip(t, []int{1, 0, 0}, "red")); p.served != "" {
		t.Fatalf("first content served as %q", p.served)
	}
	if p := n.storePack(u+"_1.0.0", testPackZip(t, []int{1, 0, 0}, "blue")); p.served != "1.0.1" {
		t.Fatalf("first change served as %q, want 1.0.1", p.served)
	}
	if p := n.storePack(u+"_1.0.0", testPackZip(t, []int{1, 0, 0}, "green")); p.served != "1.0.2" {
		t.Fatalf("second change served as %q, want 1.0.2", p.served)
	}
	if p := n.storePack(u+"_1.0.0", testPackZip(t, []int{1, 0, 0}, "blue")); p.served != "1.0.1" {
		t.Fatalf("blue again served as %q, want 1.0.1", p.served)
	}
	// The server's own 1.0.1, other content than Beacon's 1.0.1.
	if p := n.storePack(u+"_1.0.1", testPackZip(t, []int{1, 0, 1}, "yellow")); p.served != "1.0.3" {
		t.Fatalf("server 1.0.1 served as %q, want 1.0.3", p.served)
	}
	// The server's own 1.0.4, never used by Beacon: its own version.
	if p := n.storePack(u+"_1.0.4", testPackZip(t, []int{1, 0, 4}, "purple")); p.served != "" {
		t.Fatalf("server 1.0.4 served as %q, want its own", p.served)
	}
}
