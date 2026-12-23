package bridge

import (
	"bytes"
	"encoding/base64"
	"image/color"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestSkinChangedInGameGoesToTheNextServer(t *testing.T) {
	s := &switchSession{log: slog.Default(), cd: login.ClientData{SkinID: "old", SkinColour: "#b37b62", ServerAddress: "keep:1"}}
	sk := protocol.Skin{SkinID: "new", SkinImageWidth: 128, SkinImageHeight: 128, SkinData: bytes.Repeat([]byte{9}, 128*128*4),
		SkinResourcePatch: []byte(`{"geometry":{"default":"geometry.x"}}`), SkinGeometry: []byte(`{"a":1}`), GeometryDataEngineVersion: []byte("1.12.0"),
		SkinColour: color.RGBA{R: 1, G: 2, B: 3, A: 255}, ArmSize: protocol.ArmSizeSlim, PersonaSkin: true,
		PersonaPieces:    []protocol.PersonaPiece{{PieceID: "p", PieceType: protocol.PieceTypeHair, PackID: uuid.New()}},
		PieceTintColours: []protocol.PersonaPieceTintColour{{PieceType: "persona_hair", Colours: [4]color.RGBA{{R: 255, A: 255}}}}}
	send := func(sk protocol.Skin) {
		_, payload, err := splitPacket(encodePacket(&packet.PlayerSkin{UUID: uuid.New(), Skin: sk}))
		if err != nil {
			t.Fatal(err)
		}
		s.noteSkin(payload)
	}
	send(sk)
	cd := s.backendClientData(ServerConfig{Name: "a"}, false)
	if cd.SkinID != "new" || cd.SkinImageWidth != 128 || cd.SkinData != base64.StdEncoding.EncodeToString(sk.SkinData) || cd.ArmSize != "slim" ||
		cd.SkinColour != "#010203" || cd.ServerAddress != "keep:1" || !cd.PersonaSkin {
		t.Fatalf("login skin %q %dx%d %q %q", cd.SkinID, cd.SkinImageWidth, cd.SkinImageHeight, cd.ArmSize, cd.SkinColour)
	}
	if cd.PersonaPieces[0].PieceType != "persona_hair" || cd.PieceTintColours[0].PieceType != "persona_hair" || cd.PieceTintColours[0].Colours[0] != "#ffff0000" {
		t.Fatalf("persona %+v %+v", cd.PersonaPieces, cd.PieceTintColours)
	}
	if protocol.PieceTypeUnsupported != len(personaPieceNames)-1 {
		t.Fatal("piece names out of step")
	}
	bad := sk
	bad.SkinID, bad.SkinResourcePatch = "bad", []byte("no json") // a login with this would be refused
	send(bad)
	if cd = s.backendClientData(ServerConfig{Name: "a"}, false); cd.SkinID != "new" {
		t.Fatal("a broken skin was kept")
	}
}
