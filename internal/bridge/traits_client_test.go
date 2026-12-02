package bridge

import (
	"fmt"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// The states placement_direction adds, lowest first, as the 1.26.63 client adds them
// (PlacementDirection::applyToBlockType): cardinal_direction (once), corner, facing_direction,
// sixteen_way_rotation (int 0-15).
func TestPlacementDirectionAllStates(t *testing.T) {
	b := protocol.BlockEntry{Name: "x:all", Properties: map[string]any{"traits": []any{map[string]any{
		"name": "minecraft:placement_direction",
		"enabled_states": map[string]any{"cardinal_direction": uint8(1), "corner_and_cardinal_direction": uint8(1),
			"facing_direction": uint8(1), "sixteen_way_rotation": uint8(1)},
	}}}}
	if u := UnknownBlockTraits([]protocol.BlockEntry{b}); len(u) != 0 {
		t.Fatalf("unknown %v", u)
	}
	states, err := customBlockStateProps(b)
	if err != nil {
		t.Fatal(err)
	}
	axes := []blockProp{
		{"minecraft:cardinal_direction", []any{"south", "west", "north", "east"}},
		cornerState,
		{"minecraft:facing_direction", []any{"down", "up", "north", "south", "west", "east"}},
		{"minecraft:sixteen_way_rotation", nil},
	}
	for i := range 16 {
		axes[3].values = append(axes[3].values, int32(i))
	}
	count := 4 * 5 * 6 * 16
	if len(states) != count {
		t.Fatalf("%d states, want %d", len(states), count)
	}
	for i := 0; i < count; i++ {
		idx := i
		for _, a := range axes {
			want := a.values[idx%len(a.values)]
			idx /= len(a.values)
			if fmt.Sprint(states[i][a.name]) != fmt.Sprint(want) || fmt.Sprintf("%T", states[i][a.name]) != fmt.Sprintf("%T", want) {
				t.Fatalf("state %d: %s = %v (%T), want %v (%T)", i, a.name, states[i][a.name], states[i][a.name], want, want)
			}
		}
	}
}

// minecraft:connection reaches StartGame with enabled_states as an int mask: bit 1
// (cardinal_connections) adds connection_north, _east, _south, _west, bools in that order. Before,
// the mask was not read at all: the block had 16 states fewer and nothing was reported.
func TestConnectionTrait(t *testing.T) {
	fence := func(enabled any) protocol.BlockEntry {
		return protocol.BlockEntry{Name: "x:fence", Properties: map[string]any{"traits": []any{map[string]any{
			"name": "minecraft:connection", "enabled_states": enabled, "type": int32(0), "update_flags": int32(3),
		}}}}
	}
	for _, enabled := range []any{int32(1), map[string]any{"cardinal_connections": uint8(1)}} {
		b := fence(enabled)
		if u := UnknownBlockTraits([]protocol.BlockEntry{b}); len(u) != 0 {
			t.Fatalf("%v: unknown %v", enabled, u)
		}
		states, err := customBlockStateProps(b)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 16 {
			t.Fatalf("%v: %d states, want 16", enabled, len(states))
		}
		for i, dir := range []string{"north", "east", "south", "west"} {
			s := states[1<<i]
			for j, d := range []string{"north", "east", "south", "west"} {
				want := uint8(0)
				if j == i {
					want = 1
				}
				if s["minecraft:connection_"+d] != want {
					t.Fatalf("%v: state %d (%s alone) = %v", enabled, 1<<i, dir, s)
				}
			}
		}
	}
	if u := UnknownBlockTraits([]protocol.BlockEntry{fence(int32(3))}); len(u) != 1 {
		t.Fatalf("bit 2 (up/down) not reported: %v", u)
	}
}
