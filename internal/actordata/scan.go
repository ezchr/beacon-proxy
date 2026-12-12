// Package actordata reads the few things Beacon needs from a SetActorData payload without decoding
// it: the runtime id and the last value of a handful of metadata keys. A full decode builds a map
// of every metadata entry for every SetActorData, which was the largest share of Beacon's CPU
// (entities send these all the time); nearly all of them need nothing rewritten and nothing checked.
//
// Scan accepts exactly the payloads gophertunnel's decoder accepts (with limits off, as Beacon
// decodes): the same varint rules, the same type checks, the same "length exceeds the remaining
// payload" checks, and the entity properties and tick after the metadata. Where it can't be sure -
// an NBT value - it reports !ok and the caller decodes as before, so the result is never different
// from what the full decode would give.
package actordata

import (
	"encoding/binary"
	"math"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// The metadata keys Scan keeps, by index into Result.Vals.
const (
	Owner = iota
	Target
	LeashHolder
	TradeTarget
	BalloonAnchor
	Agent
	CarryBlock
	Variant
	Width
	Height
	numKeys
)

// RefKeys are the indices of the keys that hold another entity's unique id.
var RefKeys = [...]int{Owner, Target, LeashHolder, TradeTarget, BalloonAnchor, Agent}

// keyOf maps a metadata key to its index in Result.Vals, -1 for keys Scan does not keep.
func keyOf(key uint32) int {
	switch key {
	case protocol.EntityDataKeyOwner:
		return Owner
	case protocol.EntityDataKeyTarget:
		return Target
	case protocol.EntityDataKeyLeashHolder:
		return LeashHolder
	case protocol.EntityDataKeyTradeTarget:
		return TradeTarget
	case protocol.EntityDataKeyBalloonAnchor:
		return BalloonAnchor
	case protocol.EntityDataKeyAgent:
		return Agent
	case protocol.EntityDataKeyCarryBlockRuntimeID:
		return CarryBlock
	case protocol.EntityDataKeyVariant:
		return Variant
	case protocol.EntityDataKeyWidth:
		return Width
	case protocol.EntityDataKeyHeight:
		return Height
	}
	return -1
}

// Val is the last entry of one key, as the decoded map would hold it.
type Val struct {
	Present bool
	Type    uint32 // protocol.EntityDataType*
	Int     int64  // Int32 and Int64 values
	Float   float32
}

// Result is what Scan read.
type Result struct {
	RID  uint64
	Vals [numKeys]Val
}

// Int32 returns the key's value if its last entry is an Int32, as m[key].(int32) would.
func (r *Result) Int32(k int) (int32, bool) {
	v := r.Vals[k]
	return int32(v.Int), v.Present && v.Type == protocol.EntityDataTypeInt32
}

// Int64 returns the key's value if its last entry is an Int64, as m[key].(int64) would.
func (r *Result) Int64(k int) (int64, bool) {
	v := r.Vals[k]
	return v.Int, v.Present && v.Type == protocol.EntityDataTypeInt64
}

// Float32 returns the key's value if its last entry is a Float32, as m[key].(float32) would.
func (r *Result) Float32(k int) (float32, bool) {
	v := r.Vals[k]
	return v.Float, v.Present && v.Type == protocol.EntityDataTypeFloat32
}

type reader struct {
	b   []byte
	pos int
	bad bool
}

func (r *reader) byte1() byte {
	if r.pos >= len(r.b) {
		r.bad = true
		return 0
	}
	c := r.b[r.pos]
	r.pos++
	return c
}

func (r *reader) skip(n int) {
	if n < 0 || n > len(r.b)-r.pos {
		r.bad = true
		r.pos = len(r.b)
		return
	}
	r.pos += n
}

func (r *reader) remaining() int { return len(r.b) - r.pos }

// varuint32 is protocol.Reader.Varuint32.
func (r *reader) varuint32() uint32 {
	var v uint32
	for i := 0; i < 35; i += 7 {
		c := r.byte1()
		if r.bad {
			return 0
		}
		v |= uint32(c&0x7f) << i
		if c&0x80 == 0 {
			return v
		}
	}
	r.bad = true
	return 0
}

// varuint64 is protocol.Reader.Varuint64.
func (r *reader) varuint64() uint64 {
	var v uint64
	for i := 0; i < 70; i += 7 {
		c := r.byte1()
		if r.bad {
			return 0
		}
		v |= uint64(c&0x7f) << i
		if c&0x80 == 0 {
			return v
		}
	}
	r.bad = true
	return 0
}

// varint32 is protocol.Reader.Varint32.
func (r *reader) varint32() int32 {
	ux := r.varuint32()
	x := int32(ux >> 1)
	if ux&1 != 0 {
		x = ^x
	}
	return x
}

// varint64 is protocol.Reader.Varint64.
func (r *reader) varint64() int64 {
	ux := r.varuint64()
	x := int64(ux >> 1)
	if ux&1 != 0 {
		x = ^x
	}
	return x
}

// Scan reads a SetActorData payload (the packet without its header). ok is false when gophertunnel's
// decoder would fail on it, or when it holds something Scan does not read (an NBT value): decode
// those as before.
func Scan(payload []byte) (res Result, ok bool) {
	r := &reader{b: payload}
	res.RID = r.varuint64()
	count := r.varuint32()
	for i := uint32(0); i < count && !r.bad; i++ {
		key := r.varuint32()
		typ := r.varuint32()
		legacy := r.byte1()
		if r.bad || typ != uint32(legacy) {
			return res, false
		}
		var v Val
		switch typ {
		case protocol.EntityDataTypeByte:
			r.skip(1)
		case protocol.EntityDataTypeInt16:
			r.skip(2)
		case protocol.EntityDataTypeInt32:
			v.Int = int64(r.varint32())
		case protocol.EntityDataTypeFloat32:
			if r.remaining() >= 4 {
				v.Float = math.Float32frombits(binary.LittleEndian.Uint32(r.b[r.pos:]))
			}
			r.skip(4)
		case protocol.EntityDataTypeString:
			l := r.varuint32()
			if uint64(l) > math.MaxInt32 {
				return res, false
			}
			r.skip(int(l))
		case protocol.EntityDataTypeBlockPos:
			r.varint32()
			r.varint32()
			r.varint32()
		case protocol.EntityDataTypeInt64:
			v.Int = r.varint64()
		case protocol.EntityDataTypeVec3:
			r.skip(12)
		default: // NBT (not read here) or a type the decoder rejects
			return res, false
		}
		if r.bad {
			return res, false
		}
		if k := keyOf(key); k >= 0 {
			v.Present, v.Type = true, typ
			res.Vals[k] = v
		}
	}
	if r.bad {
		return res, false
	}
	// EntityProperties: integer then float properties, each a slice whose length must not exceed
	// the remaining payload (Reader.SliceLength with limits off).
	for _, floats := range [2]bool{false, true} {
		n := r.varuint32()
		if r.bad || uint64(n) > uint64(r.remaining()) {
			return res, false
		}
		for j := uint32(0); j < n && !r.bad; j++ {
			r.varuint32()
			if floats {
				r.skip(4)
			} else {
				r.varint32()
			}
		}
	}
	r.varuint64() // Tick
	if r.bad {
		return res, false
	}
	return res, true
}
