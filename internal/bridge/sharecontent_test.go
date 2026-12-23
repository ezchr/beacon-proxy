package bridge

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestShareContent(t *testing.T) {
	entry := func(id int32) map[string]any {
		return map[string]any{
			"components":         map[string]any{"minecraft:geometry": map[string]any{"identifier": "geo.a"}, "n": int32(1)},
			"properties":         []any{map[string]any{"name": "a:b", "enum": []any{int32(0), int32(1)}}},
			"vanilla_block_data": map[string]any{"block_id": id},
		}
	}
	content := func(id int32) *serverContent {
		return &serverContent{StartGame: &packet.StartGame{Blocks: []protocol.BlockEntry{{Name: "a:block", Properties: entry(id)}}}}
	}
	n := &Network{}
	a, b := content(10000), content(10001)
	n.shareContent(a)
	n.shareContent(b)
	pa, pb := a.StartGame.Blocks[0].Properties, b.StartGame.Blocks[0].Properties
	if !reflect.DeepEqual(pa, entry(10000)) || !reflect.DeepEqual(pb, entry(10001)) {
		t.Fatalf("sharing changed the definitions: %v %v", pa, pb)
	}
	same := func(x, y any) bool { return reflect.ValueOf(x).Pointer() == reflect.ValueOf(y).Pointer() }
	if !same(pa["components"], pb["components"]) || !same(pa["properties"], pb["properties"]) {
		t.Fatal("equal parts are not shared")
	}
	if same(pa["vanilla_block_data"], pb["vanilla_block_data"]) {
		t.Fatal("different parts are shared")
	}
	// Values of another type are other values: the client reads the tag.
	x, _ := n.share(map[string]any{"v": int32(1)})
	y, _ := n.share(map[string]any{"v": uint8(1)})
	if same(x, y) {
		t.Fatal("int32 1 and uint8 1 are shared")
	}
}

// TestShareContentReal measures the memory of the content cached in BEACON_CONTENT (a network folder).
func TestShareContentReal(t *testing.T) {
	dir := os.Getenv("BEACON_CONTENT")
	if dir == "" {
		t.Skip("BEACON_CONTENT not set")
	}
	for _, share := range []bool{false, true} {
		heap := func() uint64 {
			var m runtime.MemStats
			runtime.GC()
			runtime.GC()
			runtime.ReadMemStats(&m)
			return m.HeapAlloc >> 20
		}
		before := heap()
		n := &Network{}
		var all []*serverContent
		dirs, _ := os.ReadDir(dir)
		for _, d := range dirs {
			c, plain := &serverContent{}, &serverContent{}
			for id, f := range contentFiles {
				if b, err := os.ReadFile(filepath.Join(dir, d.Name(), f)); err == nil {
					c.set(id, b)
					plain.set(id, b)
				}
			}
			if share {
				n.shareContent(c)
				if c.StartGame != nil && blocksKey(c.StartGame.Blocks) != blocksKey(plain.StartGame.Blocks) {
					t.Fatalf("%s: blocks changed", d.Name())
				}
				if c.Items != nil && !reflect.DeepEqual(c.Items, plain.Items) {
					t.Fatalf("%s: items changed", d.Name())
				}
			}
			all = append(all, c)
		}
		t.Logf("shared=%v: %d MB", share, heap()-before)
		runtime.KeepAlive(all)
		runtime.KeepAlive(n)
	}
}
