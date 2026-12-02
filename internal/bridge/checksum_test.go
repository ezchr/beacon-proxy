package bridge

import (
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Issue #1, real client: the rejoin with two on-join servers' blocks failed with "Blocks between
// client and server do not match": StartGame kept the first server's block checksum while the
// client got the union palette. The client skips the check for 0.
func TestUnionStartGameHasNoBlockChecksum(t *testing.T) {
	u := &union{blocks: []protocol.BlockEntry{numberedBlock("a:stairs", 10000), numberedBlock("b:stairs", 10001)}}
	sg := &packet.StartGame{ServerBlockStateChecksum: 0x1234567890, UseBlockNetworkIDHashes: true}
	useUnionBlocks(sg, u)
	if sg.ServerBlockStateChecksum != 0 || sg.UseBlockNetworkIDHashes || len(sg.Blocks) != 2 {
		t.Fatalf("checksum %#x hashes %v blocks %d", sg.ServerBlockStateChecksum, sg.UseBlockNetworkIDHashes, len(sg.Blocks))
	}
}
