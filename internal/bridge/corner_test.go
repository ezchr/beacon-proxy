package bridge

import (
	"fmt"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// Issue #1: add-on stairs use placement_direction's corner_and_cardinal_direction, which gives the
// block minecraft:cardinal_direction and minecraft:corner (none, inner_left, inner_right,
// outer_left, outer_right). With a vertical_half that is 2 x 4 x 5 = 40 states.
func TestCornerAndCardinalDirection(t *testing.T) {
	stairs := func(enabled map[string]any) protocol.BlockEntry {
		return protocol.BlockEntry{Name: "underground:stone_stairs", Properties: map[string]any{
			"traits": []any{
				map[string]any{"name": "minecraft:placement_position", "enabled_states": map[string]any{"vertical_half": uint8(1)}},
				map[string]any{"name": "minecraft:placement_direction", "enabled_states": enabled},
			},
		}}
	}
	for _, enabled := range []map[string]any{
		{"corner_and_cardinal_direction": uint8(1)},
		{"corner_and_cardinal_direction": uint8(1), "cardinal_direction": uint8(1)}, // cardinal once
	} {
		b := stairs(enabled)
		if u := UnknownBlockTraits([]protocol.BlockEntry{b}); len(u) != 0 {
			t.Fatalf("%v: unknown trait states %v", enabled, u)
		}
		states, err := customBlockStateProps(b)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 40 {
			t.Fatalf("%v: %d states, want 40", enabled, len(states))
		}
		// Trait states in trait order, first fastest: half, then direction, then corner.
		for i, want := range []map[string]any{
			{"minecraft:vertical_half": "top", "minecraft:cardinal_direction": "south", "minecraft:corner": "none"},
			{"minecraft:vertical_half": "bottom", "minecraft:cardinal_direction": "west", "minecraft:corner": "none"},
			{"minecraft:vertical_half": "bottom", "minecraft:cardinal_direction": "south", "minecraft:corner": "inner_left"},
		} {
			at := []int{1, 2, 8}[i]
			for k, v := range want {
				if fmt.Sprint(states[at][k]) != v {
					t.Errorf("%v: state %d is %v, want %v", enabled, at, states[at], want)
				}
			}
		}
	}
	// A BDS with block-network-ids-are-hashes numbers the stairs by hash: every corner state has
	// its hash in the server's palette.
	p, err := newHashedBlockPalette([]protocol.BlockEntry{stairs(map[string]any{"corner_and_cardinal_direction": uint8(1)})})
	if err != nil {
		t.Fatal(err)
	}
	props := map[string]any{"minecraft:vertical_half": "top", "minecraft:cardinal_direction": "east", "minecraft:corner": "outer_right"}
	h := networkBlockHash("underground:stone_stairs", props)
	found := false
	for _, ph := range p.hashes {
		found = found || ph == h
	}
	if !found {
		t.Fatalf("no state of the hashed palette hashes like %v", props)
	}
}
