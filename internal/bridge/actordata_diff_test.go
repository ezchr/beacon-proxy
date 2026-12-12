package bridge

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ezchr/beacon-proxy/internal/actordata"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// rewriteOld is rewrite as it was before the SetActorData fast path (kept verbatim for this test).
func (r *rewriter) rewriteOld(raw []byte, toClient bool, pool packet.Pool) ([]byte, error) {
	if r.identity() {
		return raw, nil
	}
	id, payload, err := splitPacket(raw)
	if err != nil {
		return nil, err
	}
	if r.blocks != nil && toClient {
		switch id {
		case packet.IDLevelChunk:
			return r.rewriteLevelChunk(payload, raw)
		case packet.IDSubChunk:
			return r.rewriteSubChunk(payload, raw)
		}
	}
	if !packetMayNeedRewrite(id, pool, r.mode()) {
		return raw, nil
	}
	if leadingRIDPackets[id] && (r.blocks == nil || id != packet.IDActorEvent) {
		v, ok := peekVaruint64(payload)
		if ok && v != r.rid[0] && v != r.rid[1] {
			return raw, nil
		}
	}
	f, ok := pool[id]
	if !ok {
		return raw, nil
	}
	from, to := r.shieldIDs(toClient)
	pk := f()
	if err := decodeIntoShield(pk, payload, from); err != nil {
		return nil, err
	}
	changed := r.special(pk, toClient)
	if r.walk(reflect.ValueOf(pk), toClient) {
		changed = true
	}
	if !changed {
		return raw, nil
	}
	return encodePacketShield(pk, to), nil
}

// actorDataCorpus is every SetActorData payload the test checks: captures from real servers
// (ACTORDATA_CAPTURES, comma separated files of uint32 length + payload), synthetic ones with every
// metadata type, and broken copies of both.
func actorDataCorpus(t *testing.T) (real, synthetic, broken [][]byte) {
	for _, path := range strings.Split(os.Getenv("ACTORDATA_CAPTURES"), ",") {
		if path == "" {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for len(b) >= 4 {
			n := int(binary.LittleEndian.Uint32(b))
			if 4+n > len(b) {
				break
			}
			real = append(real, b[4:4+n])
			b = b[4+n:]
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	keys := []uint32{
		protocol.EntityDataKeyOwner, protocol.EntityDataKeyTarget, protocol.EntityDataKeyLeashHolder,
		protocol.EntityDataKeyTradeTarget, protocol.EntityDataKeyBalloonAnchor, protocol.EntityDataKeyAgent,
		protocol.EntityDataKeyCarryBlockRuntimeID, protocol.EntityDataKeyVariant, protocol.EntityDataKeyWidth,
		protocol.EntityDataKeyHeight, protocol.EntityDataKeyFlags, protocol.EntityDataKeyFlagsTwo,
		protocol.EntityDataKeyScale, protocol.EntityDataKeyName, 1, 2, 7, 90, 120,
	}
	value := func(typ int) any {
		switch typ {
		case 0:
			return byte(rng.IntN(256))
		case 1:
			return int16(rng.IntN(65536) - 32768)
		case 2:
			return int32([]int64{-1, 0, 1, 5, 7, 300, 15000, 70000, 1 << 30}[rng.IntN(9)])
		case 3:
			return []float32{0, -1, 0.6, 1.8, 2.5}[rng.IntN(5)]
		case 4:
			return strings.Repeat("x", rng.IntN(40))
		case 5:
			return map[string]any{"a": int32(rng.IntN(10)), "s": "t"}
		case 6:
			return protocol.BlockPos{int32(rng.IntN(100) - 50), int32(rng.IntN(300)), -7}
		case 7:
			return []int64{-1, 0, 1, 2, 3, 77, 1 << 40, -(1 << 40)}[rng.IntN(8)]
		default:
			return [3]float32{1, 2, 3}
		}
	}
	for i := 0; i < 20000; i++ {
		m := protocol.EntityMetadata{}
		for j := rng.IntN(8); j > 0; j-- {
			v := value(rng.IntN(9))
			if vec, ok := v.([3]float32); ok {
				m[keys[rng.IntN(len(keys))]] = mglVec(vec)
				continue
			}
			m[keys[rng.IntN(len(keys))]] = v
		}
		pk := &packet.SetActorData{EntityRuntimeID: []uint64{1, 2, 3, 77, 1 << 33}[rng.IntN(5)], EntityMetadata: m, Tick: uint64(rng.IntN(1 << 20))}
		if rng.IntN(3) == 0 {
			pk.EntityProperties.IntegerProperties = []protocol.IntegerEntityProperty{{Index: 1, Value: -3}}
			pk.EntityProperties.FloatProperties = []protocol.FloatEntityProperty{{Index: 2, Value: 0.5}}
		}
		raw := encodePacket(pk)
		_, payload, _ := splitPacket(raw)
		synthetic = append(synthetic, payload)
	}
	// Duplicate keys (the decoded map keeps the last), and a type/legacy-type mismatch.
	dup := []byte{5, 2, byte(protocol.EntityDataKeyOwner), 7, 7, 6, byte(protocol.EntityDataKeyOwner), 2, 2, 4, 0, 0, 0}
	synthetic = append(synthetic, dup, []byte{5, 1, 3, 7, 6, 2, 0, 0, 0})
	mutate := func(p []byte) {
		if len(p) == 0 {
			return
		}
		c := bytes.Clone(p)
		switch rng.IntN(3) {
		case 0:
			c = c[:rng.IntN(len(c))]
		case 1:
			c[rng.IntN(len(c))] ^= byte(1 + rng.IntN(255))
		default:
			c = append(c, byte(rng.IntN(256)))
		}
		broken = append(broken, c)
	}
	for i, p := range real {
		if i%5 == 0 {
			mutate(p)
		}
	}
	for _, p := range synthetic {
		mutate(p)
		mutate(p)
	}
	return real, synthetic, broken
}

func mglVec(v [3]float32) any { return mgl32.Vec3(v) }

func TestActorDataScanMatchesDecoder(t *testing.T) {
	real, synthetic, broken := actorDataCorpus(t)
	all := append(append(append([][]byte{}, real...), synthetic...), broken...)
	scanned, fellBack := 0, 0
	for _, p := range all {
		res, ok := actordata.Scan(p)
		var pk packet.SetActorData
		err := decodeInto(&pk, p)
		if !ok {
			fellBack++
			continue
		}
		scanned++
		if err != nil {
			t.Fatalf("scan accepted a payload the decoder rejects (%v): %x", err, p)
		}
		if res.RID != pk.EntityRuntimeID {
			t.Fatalf("rid %d, decoder %d", res.RID, pk.EntityRuntimeID)
		}
		check := func(k int, key uint32) {
			v, present := pk.EntityMetadata[key]
			got := res.Vals[k]
			if present != got.Present {
				t.Fatalf("key %d present %v, decoder %v: %x", key, got.Present, present, p)
			}
			if !present {
				return
			}
			switch x := v.(type) {
			case int32:
				if got.Type != protocol.EntityDataTypeInt32 || int32(got.Int) != x {
					t.Fatalf("key %d: %+v, decoder int32 %d", key, got, x)
				}
			case int64:
				if got.Type != protocol.EntityDataTypeInt64 || got.Int != x {
					t.Fatalf("key %d: %+v, decoder int64 %d", key, got, x)
				}
			case float32:
				if got.Type != protocol.EntityDataTypeFloat32 || got.Float != x {
					t.Fatalf("key %d: %+v, decoder float32 %v", key, got, x)
				}
			default:
				if got.Type == protocol.EntityDataTypeInt32 || got.Type == protocol.EntityDataTypeInt64 || got.Type == protocol.EntityDataTypeFloat32 {
					t.Fatalf("key %d: %+v, decoder %T", key, got, v)
				}
			}
		}
		check(actordata.Owner, protocol.EntityDataKeyOwner)
		check(actordata.Target, protocol.EntityDataKeyTarget)
		check(actordata.LeashHolder, protocol.EntityDataKeyLeashHolder)
		check(actordata.TradeTarget, protocol.EntityDataKeyTradeTarget)
		check(actordata.BalloonAnchor, protocol.EntityDataKeyBalloonAnchor)
		check(actordata.Agent, protocol.EntityDataKeyAgent)
		check(actordata.CarryBlock, protocol.EntityDataKeyCarryBlockRuntimeID)
		check(actordata.Variant, protocol.EntityDataKeyVariant)
		check(actordata.Width, protocol.EntityDataKeyWidth)
		check(actordata.Height, protocol.EntityDataKeyHeight)
	}
	t.Logf("payloads: %d real, %d synthetic, %d broken; scanned %d, left to the decoder %d", len(real), len(synthetic), len(broken), scanned, fellBack)
}

func TestActorDataRewriteSameAsBefore(t *testing.T) {
	real, synthetic, broken := actorDataCorpus(t)
	all := append(append(append([][]byte{}, real...), synthetic...), broken...)
	pool := packet.NewServerPool()
	n := 20000
	to, back := make([]uint32, n), make([]uint32, n)
	for i := range to {
		to[i] = uint32((i*7919 + 13) % n)
		back[to[i]] = uint32(i)
	}
	blocks := &blockMap{to: to, back: back}
	configs := []func(rid uint64, uid int64) *rewriter{
		func(rid uint64, uid int64) *rewriter { return newRewriter(rid, uid, rid+1000, uid+1000, nil) }, // the packet's entity is the player
		func(rid uint64, uid int64) *rewriter { return newRewriter(5, 6, 9, 10, nil) },                  // someone else
		func(rid uint64, uid int64) *rewriter { return newRewriter(1, 1, 1, 1, blocks) },                // blocks only
		func(rid uint64, uid int64) *rewriter {
			r := newRewriter(rid, uid, 3, 4, blocks)
			r.falling[3] = true
			r.falling[rid] = true
			return r
		},
		func(rid uint64, uid int64) *rewriter {
			r := newRewriter(5, 6, 9, 10, blocks)
			r.falling[rid] = true
			return r
		},
	}
	header := func(p []byte) []byte {
		h := bytes.NewBuffer(nil)
		_ = (&packet.Header{PacketID: packet.IDSetActorData}).Write(h)
		return append(h.Bytes(), p...)
	}
	same, fast := 0, 0
	for _, p := range all {
		raw := header(p)
		rid, _ := peekVaruint64(p)
		var uid int64 = 77
		if res, ok := actordata.Scan(p); ok {
			if v, ok := res.Int64(actordata.Owner); ok {
				uid = v
			}
		}
		for ci, mk := range configs {
			for _, toClient := range []bool{true, false} {
				a, b := mk(rid, uid), mk(rid, uid)
				got, gerr := a.rewrite(raw, toClient, pool)
				want, werr := b.rewriteOld(raw, toClient, pool)
				if (gerr == nil) != (werr == nil) {
					t.Fatalf("config %d toClient %v: err %v, before %v: %x", ci, toClient, gerr, werr, p)
				}
				if !bytes.Equal(got, want) && !sameActorData(got, want) {
					t.Fatalf("config %d toClient %v: output differs: %x vs %x (in %x)", ci, toClient, got, want, p)
				}
				same++
				if gerr == nil && len(got) > 0 && &got[0] == &raw[0] {
					fast++
				}
			}
		}
	}
	t.Logf("%d rewrites compared (%d payloads x %d configs x 2 directions), all identical; %d returned the packet as it came", same, len(all), len(configs), fast)
}

// sameActorData compares two encoded SetActorData by content: an NBT value in the metadata is
// written in Go's random map order, so two encodes of one packet can differ byte for byte.
func sameActorData(a, b []byte) bool {
	_, pa, err1 := splitPacket(a)
	_, pb, err2 := splitPacket(b)
	if err1 != nil || err2 != nil {
		return false
	}
	var x, y packet.SetActorData
	if decodeInto(&x, pa) != nil || decodeInto(&y, pb) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
