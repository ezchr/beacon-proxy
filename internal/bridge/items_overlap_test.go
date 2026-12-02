package bridge

import (
	"io"
	"log/slog"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Issue #1: two BDS servers with different add-ons number their custom items alike (each numbers
// them on from the last vanilla item), and their add-on block items alike (255 - block id, blocks
// from 10000). The union gives every item one number of its own, each server's items map onto
// those by name, and a client number one server does not have reaches it as air, not as that
// server's own item of the same number.
func TestUnionOverlappingAddonItems(t *testing.T) {
	n := &Network{
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		content: map[string]*serverContent{},
		packs:   map[string]*cachedPack{},
	}
	if err := n.setLive([]ServerConfig{{Name: "uno"}, {Name: "dos"}}, []string{"uno"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	bds := func(prefix string, geyserID bool) *serverContent {
		sg := &packet.StartGame{UseBlockNetworkIDHashes: true, Blocks: []protocol.BlockEntry{
			numberedBlock(prefix+":stairs", 10001),
			numberedBlock(prefix+":planks", 10000),
		}}
		reg := &packet.ItemRegistry{Items: []protocol.ItemEntry{
			{Name: "minecraft:stone", RuntimeID: 1},
			{Name: "minecraft:stick", RuntimeID: 320},
			{Name: prefix + ":sword", RuntimeID: 1100, ComponentBased: true, Data: map[string]any{"components": map[string]any{}}},
			{Name: prefix + ":gem", RuntimeID: 1101, ComponentBased: true, Data: map[string]any{"components": map[string]any{}}},
			{Name: prefix + ":planks", RuntimeID: 255 - 10000},
			{Name: prefix + ":stairs", RuntimeID: 255 - 10001},
		}}
		if geyserID {
			for i := range reg.Items {
				if reg.Items[i].ComponentBased {
					reg.Items[i].Data["id"] = int32(reg.Items[i].RuntimeID)
				}
			}
		}
		return &serverContent{StartGame: sg, Items: reg}
	}
	n.content["uno"] = bds("abt35", false)
	n.content["dos"] = bds("sunbun123", true)
	u, err := n.makeUnion("")
	if err != nil {
		t.Fatal(err)
	}
	client := map[string]int32{}
	byID := map[int16]string{}
	blockIDs := map[string]int64{}
	for _, b := range u.blocks {
		blockIDs[b.Name], _ = blockID(b)
	}
	for _, it := range u.items.Items {
		if other, dup := byID[it.RuntimeID]; dup {
			t.Errorf("%s and %s share item id %d", it.Name, other, it.RuntimeID)
		}
		byID[it.RuntimeID], client[it.Name] = it.Name, int32(it.RuntimeID)
		if id, ok := it.Data["id"]; ok && id != int32(it.RuntimeID) {
			t.Errorf("%s: number %d, its data says %v", it.Name, it.RuntimeID, id)
		}
		if it.RuntimeID < 0 && 255-int64(it.RuntimeID) != blockIDs[it.Name] {
			t.Errorf("%s: item %d is block %d to the client, its block is %d", it.Name, it.RuntimeID, 255-int64(it.RuntimeID), blockIDs[it.Name])
		}
	}
	if len(u.items.Items) != 10 {
		t.Fatalf("%d items, want 10", len(u.items.Items))
	}
	// The cached server content is not changed by the union.
	if n.content["dos"].Items.Items[2].Data["id"] != int32(1100) {
		t.Errorf("the server's cached item data was changed")
	}

	for _, s := range []string{"uno", "dos"} {
		r := newRewriter(1, 1, 1, 1, nil)
		m := newItemMap(n.content[s].Items.Items, client)
		if m == nil {
			if s == "dos" {
				t.Fatalf("dos needs renumbering")
			}
			continue
		}
		r.items.Store(m)
		seen := map[int32]string{}
		for _, it := range n.content[s].Items.Items {
			c := r.item(int32(it.RuntimeID), true)
			if c == 0 || c != client[it.Name] {
				t.Errorf("%s: %s %d reaches the client as %d, want %d", s, it.Name, it.RuntimeID, c, client[it.Name])
			}
			if other, dup := seen[c]; dup {
				t.Errorf("%s: %s and %s both reach the client as %d", s, it.Name, other, c)
			}
			seen[c] = it.Name
			if back := r.item(c, false); back != int32(it.RuntimeID) {
				t.Errorf("%s: %s goes back as %d, want %d", s, it.Name, back, it.RuntimeID)
			}
		}
		// The other server's sword, held by the client, is not this server's sword.
		other := "abt35:sword"
		if s == "uno" {
			other = "sunbun123:sword"
		}
		if got := r.item(client[other], false); got != 0 {
			t.Errorf("%s: the client's %s (%d) reaches the server as its item %d", s, other, client[other], got)
		}
	}
}

// Item ids outside item stacks (a potion recipe's reagent, CompletedUsingItem) are renumbered too.
func TestRewriteItemIDFields(t *testing.T) {
	r := newRewriter(1, 1, 1, 1, nil)
	r.items.Store(&itemMap{to: map[int32]int32{1100: 1200, 427: 427}, back: map[int32]int32{1200: 1100, 427: 427}})
	pk := &packet.CraftingData{PotionRecipes: []protocol.PotionRecipe{{InputPotionID: 427, ReagentItemID: 1100, OutputPotionID: 427}}}
	out, err := r.rewrite(encodePacket(pk), true, packet.NewServerPool())
	if err != nil {
		t.Fatal(err)
	}
	got := &packet.CraftingData{}
	_, payload, _ := splitPacket(out)
	if err := decodeInto(got, payload); err != nil {
		t.Fatal(err)
	}
	if len(got.PotionRecipes) != 1 || got.PotionRecipes[0].ReagentItemID != 1200 {
		t.Fatalf("potion recipe reagent not renumbered: %+v", got.PotionRecipes)
	}
	used := &packet.CompletedUsingItem{UsedItemID: 1100, UseMethod: 1}
	if out, err = r.rewrite(encodePacket(used), true, packet.NewServerPool()); err != nil {
		t.Fatal(err)
	}
	_, payload, _ = splitPacket(out)
	gotUsed := &packet.CompletedUsingItem{}
	if err := decodeInto(gotUsed, payload); err != nil {
		t.Fatal(err)
	}
	if gotUsed.UsedItemID != 1200 {
		t.Fatalf("UsedItemID %d, want 1200", gotUsed.UsedItemID)
	}
}
