package bridge

import (
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// A column the server sent in request mode is never answered with air: its requests go to the
// server (subForward), also ones that waited for it before it came.
func TestRequestModeColumnNotAired(t *testing.T) {
	air := blockState{Name: "minecraft:air", Properties: encodeProperties(nil)}
	s := &switchSession{chunkRadius: 8, palette: &blockPalette{index: map[blockState]uint32{air: 1}}}
	req := &packet.SubChunkRequest{Position: protocol.SubChunkPos{3, 4, 5}, Offsets: []protocol.SubChunkOffset{{0, 0, 0}, {0, 1, 0}}}
	now := time.Now()
	s.mu.Lock()
	if out := s.serveLocked(req, now); len(out) != 0 {
		t.Fatalf("a column not sent yet got an answer right away: %d", len(out))
	}
	if len(s.subPending[[2]int32{3, 5}]) != 2 {
		t.Fatalf("requests not waiting: %v", s.subPending)
	}
	lc := &packet.LevelChunk{Position: protocol.ChunkPos{3, 5}, SubChunkLimit: protocol.Option(int32(24))}
	s.keepColumn(lc, nil)
	if _, waiting := s.subPending[[2]int32{3, 5}]; waiting {
		t.Fatal("requests for a request-mode column still wait (they would get air)")
	}
	if pks := s.expireLocked(now.Add(10 * time.Second)); len(pks) != 0 {
		t.Fatalf("air sent for a request-mode column: %d packets", len(pks))
	}
	if out := s.serveLocked(req, now); len(out) != 0 || len(s.subForward) != 2 {
		t.Fatalf("a later request was not passed on: out %d forward %d", len(out), len(s.subForward))
	}
	s.subForward = nil
	cached := &packet.LevelChunk{Position: protocol.ChunkPos{3, 5}, CacheEnabled: true}
	s.keepColumn(cached, nil)
	if out := s.serveLocked(req, now); len(out) != 0 || len(s.subForward) != 0 || len(s.subPending) != 0 {
		t.Fatalf("a cached column's request got air, forward or a wait: out %d forward %d pending %d", len(out), len(s.subForward), len(s.subPending))
	}
	s.mu.Unlock()
}
