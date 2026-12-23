package bridge

import (
	"bytes"
	"testing"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestTrustSkins(t *testing.T) {
	sk := protocol.Skin{SkinID: "a", SkinImageWidth: 64, SkinImageHeight: 64, SkinData: bytes.Repeat([]byte{7}, 64*64*4),
		SkinResourcePatch: []byte(`{"geometry":{"default":"geometry.humanoid.custom"}}`), SkinGeometry: []byte("{}"),
		FullID: "a", Trusted: protocol.Option(false)}
	raw := encodePacket(&packet.PlayerList{Entries: []protocol.PlayerListEntry{
		{ActionType: protocol.PlayerListActionAdd, UUID: uuid.New(), EntityUniqueID: 5, Username: "A", Skin: sk},
		{ActionType: protocol.PlayerListActionRemove, UUID: uuid.New()},
	}})
	out := trustSkins(raw)
	_, payload, err := splitPacket(out)
	if err != nil {
		t.Fatal(err)
	}
	var pk packet.PlayerList
	if err := decodeInto(&pk, payload); err != nil {
		t.Fatal(err)
	}
	if v, ok := pk.Entries[0].Skin.Trusted.Value(); !ok || !v || pk.Entries[0].Username != "A" || !bytes.Equal(pk.Entries[0].Skin.SkinData, sk.SkinData) {
		t.Fatalf("not trusted or changed otherwise: %v %v %q", ok, v, pk.Entries[0].Username)
	}
	if pk.Entries[1].ActionType != protocol.PlayerListActionRemove {
		t.Fatal("the removal is gone")
	}
	if again := trustSkins(out); &again[0] != &out[0] {
		t.Fatal("a trusted list was encoded again")
	}
	_, payload, _ = splitPacket(trustSkins(encodePacket(&packet.PlayerSkin{UUID: uuid.New(), Skin: sk})))
	var ps packet.PlayerSkin
	if err := decodeInto(&ps, payload); err != nil {
		t.Fatal(err)
	}
	if v, _ := ps.Skin.Trusted.Value(); !v {
		t.Fatal("PlayerSkin not trusted")
	}
}
