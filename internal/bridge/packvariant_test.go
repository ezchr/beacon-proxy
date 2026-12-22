package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

// A player who took lulu's packs before still joins again to go there: their client may have deleted
// them since, and only a join shows that and downloads them.
func TestOnJoinAlwaysJoinsAgain(t *testing.T) {
	n := packsNetwork(t)
	n.Dir = t.TempDir()
	// The memory of an older Beacon counts for nothing.
	if err := os.WriteFile(filepath.Join(n.Dir, "onjoin-packs.json"), []byte(`{"222":{"lulu":"x|0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	toKits := n.unionVariant("kits")
	if toKits != "" || !n.packRejoinNeeded(*n.server("lulu"), toKits) {
		t.Fatalf("a join for kits (%q) goes on to lulu without a join for its packs", toKits)
	}
	if toLulu := n.unionVariant("lulu"); toLulu != "lulu" || n.packRejoinNeeded(*n.server("lulu"), toLulu) {
		t.Fatalf("a join for lulu (%q) needs another one", toLulu)
	}
}

// Two on-join servers' packs at once, in one shared union variant.
func TestTwoOnJoinVariants(t *testing.T) {
	n := packsNetwork(t)
	if v := n.normVariant("skygen,LULU,kits,lulu"); v != "lulu,skygen" {
		t.Fatalf("norm %q", v)
	}
	u := unionPacks(t, n, "lulu,skygen")
	if len(u.packsInfo.TexturePacks) != 3 {
		t.Fatalf("%d packs, want kits+lulu+skygen", len(u.packsInfo.TexturePacks))
	}
	if n.packRejoinNeeded(*n.server("skygen"), "lulu,skygen") || n.packRejoinNeeded(*n.server("lulu"), "lulu,skygen") {
		t.Fatal("join again for packs the client has")
	}
	s, _ := packsSession(n, "111", "lulu,skygen")
	s.packKeys = packKeys(u.packsInfo)
	n.content["skygen"].PacksInfo.TexturePacks[0].Version = "1.0.1" // skygen updates its pack
	n.packs[skygenPack.String()+"_1.0.1"] = &cachedPack{data: []byte{3}}
	n.contentGen++
	if !s.packsOutdated(*n.server("skygen")) || s.packsOutdated(*n.server("lulu")) || s.packsChanged("kits") {
		t.Fatal("a change to skygen's packs counts for the wrong servers")
	}
}
