package bridge

import (
	"bytes"
	"crypto/rand"
	"testing"
)

// A pack stored with a data folder is served from a file, chunk by chunk, byte for byte.
func TestPackServedFromDisk(t *testing.T) {
	n := &Network{Dir: t.TempDir(), packs: map[string]*cachedPack{}}
	data := make([]byte, 3*packChunkSize+123)
	_, _ = rand.Read(data)
	p := n.storePack("11111111-2222-3333-4444-555555555555_1.0.0", append([]byte(nil), data...))
	if p.data != nil || p.f == nil {
		t.Fatalf("pack still in memory (data %d bytes, file %v)", len(p.data), p.f != nil)
	}
	if p.length() != len(data) {
		t.Fatalf("length %d, want %d", p.length(), len(data))
	}
	var got []byte
	for off := 0; off < p.length(); off += packChunkSize {
		b, err := p.chunk(off, min(off+packChunkSize, p.length()))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, b...)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("served bytes differ from the pack")
	}
	// Without a data folder the pack stays in memory.
	m := &Network{packs: map[string]*cachedPack{}}
	if q := m.storePack("11111111-2222-3333-4444-555555555556_1.0.0", data); q.data == nil || q.f != nil {
		t.Fatal("pack without a data folder left memory")
	}
}
