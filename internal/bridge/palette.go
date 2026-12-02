package bridge

import (
	"bytes"
	_ "embed"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/sandertv/gophertunnel/minecraft/nbt"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// The block palette: what a client numbers block states by. With block network id hashes off (both
// Dragonfly and Geyser leave them off), a block's runtime id is its index in the list of every
// vanilla block state plus the states of the custom blocks the server announced in StartGame, sorted
// (stably) by the FNV-1 64-bit hash of the block name. Two servers with different custom blocks so
// number most blocks differently, and the relay renumbers between them.

// vanillaBlockStates is every vanilla block state of the relay's protocol, in order, as network
// NBT (Dragonfly's block_states.nbt for 1.26.60). It must be updated with the protocol version.
//
//go:embed block_states.nbt
var vanillaBlockStates []byte

// blockState is one entry of a palette: a block name and its encoded properties.
type blockState struct {
	Name       string
	Properties string // canonical encoding, see encodeProperties
}

// vanillaStates is the decoded vanillaBlockStates, and vanillaNames the set of names in it.
var vanillaStates, vanillaNames = decodeBlockStates(vanillaBlockStates)

// vanillaHashes is the network block hash of every vanilla state: what a server with block network
// id hashes on (a world hosted by a Bedrock client) numbers blocks by.
var vanillaHashes = func() map[blockState]uint32 {
	m := make(map[blockState]uint32, len(vanillaStates))
	dec := nbt.NewDecoder(bytes.NewBuffer(vanillaBlockStates))
	for {
		var s struct {
			Name       string         `nbt:"name"`
			Properties map[string]any `nbt:"states"`
			Version    int32          `nbt:"version"`
		}
		if err := dec.Decode(&s); err != nil {
			break
		}
		m[blockState{Name: s.Name, Properties: encodeProperties(s.Properties)}] = networkBlockHash(s.Name, s.Properties)
	}
	return m
}()

// vanillaFor returns the vanilla states and names a client of protocol proto numbers blocks by.
func vanillaFor(proto int32) ([]blockState, map[string]bool) {
	return vanillaStates, vanillaNames
}

func decodeBlockStates(data []byte) ([]blockState, map[string]bool) {
	dec := nbt.NewDecoder(bytes.NewBuffer(data))
	var states []blockState
	names := map[string]bool{}
	for {
		var s struct {
			Name       string         `nbt:"name"`
			Properties map[string]any `nbt:"states"`
			Version    int32          `nbt:"version"`
		}
		if err := dec.Decode(&s); err != nil {
			break
		}
		states = append(states, blockState{Name: s.Name, Properties: encodeProperties(s.Properties)})
		names[s.Name] = true
	}
	return states, names
}

// encodeProperties encodes block properties canonically, so equal states encode equally.
func encodeProperties(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%v;", k, m[k])
	}
	return b.String()
}

// blockPalette is the full numbering a client uses for one set of custom blocks.
type blockPalette struct {
	states []blockState
	index  map[blockState]uint32
	// custom is the sorted names of the non-vanilla custom blocks, which identify the palette.
	custom []string
	// vanilla is the number of vanilla states, which differs between protocol versions.
	vanilla int
	// hashes, for a server with block network id hashes on, is the network hash of each state: its
	// id on that server. A state without one (0xffffffff) comes out as air.
	hashes []uint32

	namesOnce sync.Once
	names     map[string][]uint32
}

// newBlockPalette builds the palette a client of the relay's protocol builds from StartGame's custom
// block list.
func newBlockPalette(blocks []protocol.BlockEntry) (*blockPalette, error) {
	return newBlockPaletteFor(blocks, 0)
}

// newBlockPaletteFor builds the palette a client of protocol proto builds from StartGame's custom
// block list.
func newBlockPaletteFor(blocks []protocol.BlockEntry, proto int32) (*blockPalette, error) {
	vanilla, names := vanillaFor(proto)
	states := slices.Clone(vanilla)
	var custom []string
	for _, b := range blocks {
		if names[b.Name] {
			// A vanilla data-driven block: StartGame only carries its components, the states are
			// already in the vanilla list.
			continue
		}
		perms, err := customBlockStates(b)
		if err != nil {
			return nil, fmt.Errorf("custom block %s: %w", b.Name, err)
		}
		states = append(states, perms...)
		custom = append(custom, b.Name)
	}
	sort.SliceStable(states, func(i, j int) bool {
		return fnv164(states[i].Name) < fnv164(states[j].Name)
	})
	p := &blockPalette{states: states, index: make(map[blockState]uint32, len(states)), custom: custom, vanilla: len(vanilla)}
	sort.Strings(p.custom)
	for i, s := range states {
		p.index[s] = uint32(i)
	}
	return p, nil
}

// newHashedBlockPalette is newBlockPalette for a server with block network id hashes on (BDS with
// block-network-ids-are-hashes, a world a Bedrock client hosts): the same states, numbered by their
// network hashes. The server hashes its add-on blocks' states the same way as vanilla ones: without
// them every add-on block came out as air (invisible, and gone again right after placing one).
func newHashedBlockPalette(blocks []protocol.BlockEntry) (*blockPalette, error) {
	p, err := newBlockPalette(blocks)
	if err != nil {
		return nil, err
	}
	custom := map[blockState]uint32{}
	_, names := vanillaFor(0)
	for _, b := range blocks {
		if names[b.Name] {
			continue
		}
		perms, err := customBlockStateProps(b)
		if err != nil {
			return nil, fmt.Errorf("custom block %s: %w", b.Name, err)
		}
		for _, props := range perms {
			custom[blockState{Name: b.Name, Properties: encodeProperties(props)}] = networkBlockHash(b.Name, props)
		}
	}
	p.hashes = make([]uint32, len(p.states))
	for i, s := range p.states {
		h, ok := vanillaHashes[s]
		if !ok {
			h, ok = custom[s]
		}
		if !ok {
			h = 0xffffffff
		}
		p.hashes[i] = h
	}
	return p, nil
}

// networkBlockHash is the client's network block hash of a state: FNV-1a (32 bit) of the state as
// little-endian NBT with its properties sorted, as Dragonfly's world.networkBlockHash.
func networkBlockHash(name string, properties map[string]any) uint32 {
	if name == "minecraft:unknown" {
		return 0xfffffffe
	}
	keys := make([]string, 0, len(properties))
	for k := range properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var data []byte
	str := func(s string) {
		data = append(data, byte(len(s)), byte(len(s)>>8))
		data = append(data, s...)
	}
	data = append(data, 10, 0, 0, 8)
	str("name")
	str(name)
	data = append(data, 10)
	str("states")
	for _, k := range keys {
		switch v := properties[k].(type) {
		case string:
			data = append(data, 8)
			str(k)
			str(v)
		case uint8:
			data = append(data, 1)
			str(k)
			data = append(data, v)
		case int8:
			data = append(data, 1)
			str(k)
			data = append(data, byte(v))
		case bool:
			data = append(data, 1)
			str(k)
			if v {
				data = append(data, 1)
			} else {
				data = append(data, 0)
			}
		case int16:
			data = append(data, 2)
			str(k)
			data = append(data, byte(v), byte(v>>8))
		case uint16:
			data = append(data, 2)
			str(k)
			data = append(data, byte(v), byte(v>>8))
		case int32:
			data = append(data, 3)
			str(k)
			data = append(data, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
		case uint32:
			data = append(data, 3)
			str(k)
			data = append(data, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
		}
	}
	data = append(data, 0, 0)
	h := uint32(2166136261)
	for _, b := range data {
		h ^= uint32(b)
		h *= 16777619
	}
	return h
}

// customBlockStates lists a custom block's states in the order the client registers them: every
// combination of its properties' values, the FIRST property changing fastest (as Geyser generates
// them, matching the client). Property values come as whatever NBT list type the server used
// (strings, ints, bytes for booleans).
func customBlockStates(b protocol.BlockEntry) ([]blockState, error) {
	perms, err := customBlockStateProps(b)
	if err != nil {
		return nil, err
	}
	out := make([]blockState, len(perms))
	for i, props := range perms {
		out[i] = blockState{Name: b.Name, Properties: encodeProperties(props)}
	}
	return out, nil
}

// customBlockStateProps is customBlockStates with each state's properties as their NBT values (what
// the network hash of a state is made of).
func customBlockStateProps(b protocol.BlockEntry) ([]map[string]any, error) {
	props, _ := b.Properties["properties"].([]any)
	type prop = blockProp
	// The order the game numbers a block's states in, the first changing fastest: the states its
	// traits add, in the order the entry lists the traits, then its own properties in the order
	// the entry lists them. Checked against a BDS numbering blocks itself (hashes off): with the
	// two groups the other way round a block still has the right number of states, but shows as
	// another of them (a different facing, a different fill level).
	ps := append([]prop(nil), traitProps(b)...)
	for _, p := range props {
		m, ok := p.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("property is %T", p)
		}
		name, _ := m["name"].(string)
		values := anySlice(m["enum"])
		if name == "" || len(values) == 0 {
			return nil, fmt.Errorf("property %v has no name or values", m)
		}
		ps = append(ps, prop{name, values})
	}
	// (Traits add states of their own, a BDS add-on's pillar: 6 block faces. Without them every
	// block sorted after is off.)
	if len(ps) == 0 {
		return []map[string]any{{}}, nil
	}
	total := 1
	for _, p := range ps {
		total *= len(p.values)
	}
	out := make([]map[string]any, 0, total)
	for i := 0; i < total; i++ {
		cur := make(map[string]any, len(ps))
		idx := i
		for _, p := range ps {
			cur[p.name] = p.values[idx%len(p.values)]
			idx /= len(p.values)
		}
		out = append(out, cur)
	}
	return out, nil
}

// blockProp is one block state and its values, in the order the client lists them.
type blockProp struct {
	name   string
	values []any
}

// traitStates are the states each block trait can enable, in the order the client adds them, with
// their values in the client's order. From the 1.26.63 client: PlacementDirection::applyToBlockType
// adds cardinal_direction (also for corner_and_cardinal_direction, then corner), facing_direction,
// sixteen_way_rotation (an int, 0-15); PlacementPosition::applyToBlockType adds block_face, then
// vertical_half. The facing values are Facing::TO_STRING_ARR, the corner ones CornerShape's names.
var traitStates = map[string][]blockProp{
	"minecraft:placement_position": {
		{"minecraft:block_face", []any{"down", "up", "north", "south", "west", "east"}},
		{"minecraft:vertical_half", []any{"bottom", "top"}},
	},
	"minecraft:placement_direction": {
		{"minecraft:cardinal_direction", []any{"south", "west", "north", "east"}},
		{"minecraft:facing_direction", []any{"down", "up", "north", "south", "west", "east"}},
		{"minecraft:sixteen_way_rotation", []any{int32(0), int32(1), int32(2), int32(3), int32(4), int32(5), int32(6), int32(7),
			int32(8), int32(9), int32(10), int32(11), int32(12), int32(13), int32(14), int32(15)}},
	},
}

// connectionTrait is minecraft:connection. Its enabled_states reach StartGame as an int bit mask, not
// as a compound of flags: bit 1 is cardinal_connections, which adds connection_north, _east, _south
// and _west (bools, in that order: Connection::applyToBlockType in the 1.26.63 client). Bit 2 adds
// two more states (up and down) that no add-on can enable yet: reported as unknown.
const connectionTrait = "minecraft:connection"

var connectionStates = []blockProp{
	{"minecraft:connection_north", []any{uint8(0), uint8(1)}},
	{"minecraft:connection_east", []any{uint8(0), uint8(1)}},
	{"minecraft:connection_south", []any{uint8(0), uint8(1)}},
	{"minecraft:connection_west", []any{uint8(0), uint8(1)}},
}

const (
	placementDirectionTrait = "minecraft:placement_direction"
	cornerFlag              = "corner_and_cardinal_direction"
)

// cornerState is the stair shape (minecraft:corner) of a corner_and_cardinal_direction block, in the
// client's value order.
var cornerState = blockProp{"minecraft:corner", []any{"none", "inner_left", "inner_right", "outer_left", "outer_right"}}

// multiBlockTrait is the trait of a block made of several parts (a curtain two blocks high): its
// state minecraft:multi_block_part numbers the parts from 0, as many as the trait's part_count.
const multiBlockTrait = "minecraft:multi_block"

func traitOn(v any) bool { return v != nil && fmt.Sprint(v) != "0" && fmt.Sprint(v) != "false" }

// traitProps lists the states a custom block's traits enable ("traits" in its StartGame entry).
func traitProps(b protocol.BlockEntry) []blockProp {
	out, _ := traitPropsKnown(b)
	return out
}

// traitPropsKnown is traitProps and the enabled trait states the relay has no values for
// ("trait/state"). Each of those is a state the client counts and the relay does not: the block
// has too few states here, and every block numbered after it is off.
func traitPropsKnown(b protocol.BlockEntry) (out []blockProp, unknown []string) {
	for _, t := range anySlice(b.Properties["traits"]) {
		m, _ := t.(map[string]any)
		name, _ := m["name"].(string)
		enabled, _ := m["enabled_states"].(map[string]any)
		known := map[string]bool{}
		if name == connectionTrait {
			mask, ok := intValue(m["enabled_states"])
			if !ok && enabled != nil {
				// A compound of flags, as the add-on's JSON names them.
				for short, on := range enabled {
					switch {
					case !traitOn(on):
					case short == "cardinal_connections":
						mask |= 1
					default:
						unknown = append(unknown, name+"/"+short)
					}
				}
			}
			if mask&1 != 0 {
				out = append(out, connectionStates...)
			}
			if mask&^1 != 0 {
				unknown = append(unknown, fmt.Sprintf("%s/states %#x", name, mask&^1))
			}
			continue
		}
		if name == multiBlockTrait {
			known["multi_block"], known["multi_block_part"] = true, true
			if traitOn(enabled["multi_block"]) || traitOn(enabled["multi_block_part"]) {
				n := 0
				switch c := m["part_count"].(type) {
				case int32:
					n = int(c)
				case int64:
					n = int(c)
				case uint8:
					n = int(c)
				case int16:
					n = int(c)
				}
				if n < 1 || n > 64 {
					unknown = append(unknown, name+"/part_count")
					continue
				}
				parts := make([]any, n)
				for i := range parts {
					// The client writes the part as a 2-bit int: parts past 3 come out as 0.
					if i < 4 {
						parts[i] = int32(i)
					} else {
						parts[i] = int32(0)
					}
				}
				out = append(out, blockProp{"minecraft:multi_block_part", parts})
			}
		}
		// corner_and_cardinal_direction (custom stairs) enables two states: the cardinal
		// direction (once, also when cardinal_direction is enabled too) and the corner after it.
		corner := name == placementDirectionTrait && traitOn(enabled[cornerFlag])
		if name == placementDirectionTrait {
			known[cornerFlag] = true
		}
		for _, st := range traitStates[name] {
			short := st.name[len("minecraft:"):]
			known[short] = true
			cardinal := corner && st.name == "minecraft:cardinal_direction"
			if traitOn(enabled[short]) || cardinal {
				out = append(out, st)
			}
			if cardinal {
				out = append(out, cornerState)
			}
		}
		for short, on := range enabled {
			if traitOn(on) && !known[short] {
				unknown = append(unknown, name+"/"+short)
			}
		}
	}
	sort.Strings(unknown)
	return out, unknown
}

// UnknownBlockTraits lists, for a server's custom blocks, the enabled trait states the relay cannot
// number ("trait/state" -> how many blocks use it). Not empty means blocks will look wrong on
// that server, and on every server when players have its blocks too.
func UnknownBlockTraits(blocks []protocol.BlockEntry) map[string]int {
	out := map[string]int{}
	for _, b := range blocks {
		_, unknown := traitPropsKnown(b)
		for _, u := range unknown {
			out[u]++
		}
	}
	return out
}

// anySlice returns the elements of any slice (an NBT list decodes to []any, []int32, []string...).
func anySlice(v any) []any {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) {
		return nil
	}
	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}
	return out
}

// fnv164 is the FNV-1 64-bit hash (multiply, then xor) the palette is sorted by.
func fnv164(s string) uint64 {
	h := uint64(0xcbf29ce484222325)
	for i := 0; i < len(s); i++ {
		h *= 1099511628211
		h ^= uint64(s[i])
	}
	return h
}

// sameCustomBlocks reports whether two palettes number every block the same.
func (p *blockPalette) sameAs(o *blockPalette) bool {
	return slices.Equal(p.custom, o.custom) && p.vanilla == o.vanilla && len(p.states) == len(o.states)
}

// blockMap renumbers runtime ids of one palette to another. A state missing from the target maps to
// its air id.
type blockMap struct {
	to   []uint32 // from id -> to id
	back []uint32 // to id -> from id
	// hashTo replaces to for a server numbering by network hashes: hash -> to id.
	hashTo  map[uint32]uint32
	fromAir uint32 // air in the from palette
	toAir   uint32 // air in the to palette
}

// isAir reports whether id is air: in the target palette if to, else in the source one.
func (m *blockMap) isAir(id uint32, to bool) bool {
	if to {
		return id == m.fromAir
	}
	return id == m.toAir
}

func newBlockMap(from, to *blockPalette) *blockMap {
	air := to.index[blockState{Name: "minecraft:air", Properties: encodeProperties(nil)}]
	fromAir := from.index[blockState{Name: "minecraft:air", Properties: encodeProperties(nil)}]
	m := &blockMap{to: make([]uint32, len(from.states)), back: make([]uint32, len(to.states)), fromAir: fromAir, toAir: air}
	for i := range m.back {
		m.back[i] = fromAir
	}
	// A custom block with one state on both sides matches by name: Dragonfly announces the Ores
	// Plus blocks without properties, Geyser with its fixed note block ones (instrument=harp;
	// note=N;powered=true), and an exact match only would turn them into air (invisible items).
	single := map[string]uint32{}
	count := map[string]int{}
	for i, s := range to.states {
		if count[s.Name]++; count[s.Name] == 1 {
			single[s.Name] = uint32(i)
		}
	}
	fromCount := map[string]int{}
	for _, s := range from.states {
		fromCount[s.Name]++
	}
	for i, s := range from.states {
		id, ok := to.index[s]
		if !ok && count[s.Name] == 1 && fromCount[s.Name] == 1 {
			id, ok = single[s.Name], true
		}
		if !ok {
			id, ok = closestState(s, to)
		}
		if !ok {
			id = air
		}
		m.to[i] = id
		if ok {
			m.back[id] = uint32(i)
		}
	}
	// States only the target has, such as a block that got properties in a newer version (1.26.60
	// added connections to redstone wire, fire and chorus plants), go back to the closest source one.
	for id, s := range to.states {
		if m.back[id] != fromAir || s.Name == "minecraft:air" {
			continue
		}
		if i, ok := closestState(s, from); ok {
			m.back[id] = i
		}
	}
	if from.hashes != nil {
		// The server numbers by network hashes: key the forward map by hash and give hashes back.
		m.hashTo = make(map[uint32]uint32, len(from.hashes))
		for i, h := range from.hashes {
			if h != 0xffffffff {
				m.hashTo[h] = m.to[i]
			}
		}
		for id, i := range m.back {
			m.back[id] = from.hashes[i]
		}
		m.fromAir = from.hashes[m.fromAir]
		m.to = nil
	}
	return m
}

// closestState finds the state of p with the same name whose properties include all of s's, or are
// all included in s's, sharing the most properties (the first such state on a tie: the block's
// default values come first). It matches a block whose properties changed between protocol versions.
func closestState(s blockState, p *blockPalette) (uint32, bool) {
	want := propertySet(s.Properties)
	best, bestN := uint32(0), -1
	for _, i := range p.byName()[s.Name] {
		have := propertySet(p.states[i].Properties)
		n := 0
		for k := range want {
			if have[k] {
				n++
			}
		}
		if (n == len(want) || n == len(have)) && n > bestN {
			best, bestN = i, n
		}
	}
	return best, bestN >= 0
}

// propertySet splits encoded properties into their "key=value" pairs.
func propertySet(props string) map[string]bool {
	set := map[string]bool{}
	for _, kv := range strings.Split(props, ";") {
		if kv != "" {
			set[kv] = true
		}
	}
	return set
}

// byName lists the ids of p's states by block name, in palette order.
func (p *blockPalette) byName() map[string][]uint32 {
	p.namesOnce.Do(func() {
		p.names = map[string][]uint32{}
		for i, s := range p.states {
			p.names[s.Name] = append(p.names[s.Name], uint32(i))
		}
	})
	return p.names
}

// forward renumbers a backend id for the client; reverse a client id for the backend.
func (m *blockMap) forward(id uint32) uint32 {
	if m.hashTo != nil {
		if to, ok := m.hashTo[id]; ok {
			return to
		}
		return m.toAir
	}
	if int(id) < len(m.to) {
		return m.to[id]
	}
	return id
}

func (m *blockMap) reverse(id uint32) uint32 {
	if int(id) < len(m.back) {
		return m.back[id]
	}
	return id
}

// PaletteNames lists the block names a client numbers by, given StartGame's custom blocks (for
// tests and tools).
func PaletteNames(blocks []protocol.BlockEntry) ([]string, error) {
	return PaletteNamesFor(blocks, 0)
}

// PaletteNamesFor is PaletteNames for a client of protocol proto.
func PaletteNamesFor(blocks []protocol.BlockEntry, proto int32) ([]string, error) {
	p, err := newBlockPaletteFor(blocks, proto)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(p.states))
	for i, s := range p.states {
		names[i] = s.Name
	}
	return names, nil
}

// ChunkPaletteIDs lists the block runtime ids in the palettes of n network-encoded sub-chunks (for
// tests and tools).
func ChunkPaletteIDs(data []byte, n int) ([]uint32, error) {
	var ids []uint32
	_, err := rewriteSubChunks(data, n, func(id uint32) uint32 {
		ids = append(ids, id)
		return id
	})
	return ids, err
}

// intValue reads an NBT integer of any width.
func intValue(v any) (int64, bool) {
	switch n := v.(type) {
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case int16:
		return int64(n), true
	case uint8:
		return int64(n), true
	}
	return 0, false
}
