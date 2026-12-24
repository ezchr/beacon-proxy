package bridge

import (
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// TestReloadedServerKeepsSavedContent adds a server Beacon knew in an earlier run. What it sends is
// on disk already, so record skips it; without loading it nobody could join until a restart.
func TestReloadedServerKeepsSavedContent(t *testing.T) {
	dir := t.TempDir()
	lobby := ServerConfig{Name: "lobby", Address: "127.0.0.1:1", Transport: "raknet"}
	kits := ServerConfig{Name: "kits", Address: "127.0.0.1:1", Transport: "raknet"}
	first := &Network{Dir: dir, Servers: []ServerConfig{lobby, kits}, Default: "lobby"}
	if err := first.Init(); err != nil {
		t.Fatal(err)
	}
	_, payload, err := splitPacket(encodePacket(&packet.StartGame{WorldName: "kits"}))
	if err != nil {
		t.Fatal(err)
	}
	first.record("kits", packet.IDStartGame, payload)

	n := &Network{Dir: dir, Servers: []ServerConfig{lobby}, Default: "lobby"}
	if err := n.Init(); err != nil {
		t.Fatal(err)
	}
	if err := n.Reload([]ServerConfig{lobby, kits}, []string{"lobby"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !n.Learned("kits") {
		t.Fatal("the added server's saved content was not loaded")
	}
}
