package bridge

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func benchPayloads(b *testing.B) [][]byte {
	raw, err := os.ReadFile(os.Getenv("ACTORDATA_BENCH"))
	if err != nil {
		b.Skip("ACTORDATA_BENCH not set")
	}
	var out [][]byte
	for len(raw) >= 4 {
		n := int(binary.LittleEndian.Uint32(raw))
		if 4+n > len(raw) {
			break
		}
		h := bytes.NewBuffer(nil)
		_ = (&packet.Header{PacketID: packet.IDSetActorData}).Write(h)
		out = append(out, append(h.Bytes(), raw[4:4+n]...))
		raw = raw[4+n:]
	}
	return out
}

// A player who switched servers: entity ids swapped (and blocks renumbered).
func benchRewriter() *rewriter {
	n := 20000
	to, back := make([]uint32, n), make([]uint32, n)
	for i := range to {
		to[i], back[i] = uint32(i), uint32(i)
	}
	return newRewriter(5, 6, 9, 10, &blockMap{to: to, back: back})
}

func BenchmarkActorDataNew(b *testing.B) {
	pks, r, pool := benchPayloads(b), benchRewriter(), packet.NewServerPool()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.rewrite(pks[i%len(pks)], true, pool)
	}
}

func BenchmarkActorDataOld(b *testing.B) {
	pks, r, pool := benchPayloads(b), benchRewriter(), packet.NewServerPool()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.rewriteOld(pks[i%len(pks)], true, pool)
	}
}
