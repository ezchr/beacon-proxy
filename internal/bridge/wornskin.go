package bridge

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/color"
	"math"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// A player who changes their skin in game tells the server they are on (PlayerSkin). The servers they
// move to afterwards learn their skin from the login the relay makes, which was the skin they
// connected with: noteSkin remembers the change and wearSkin puts it in those logins.

// noteSkin keeps the skin of a PlayerSkin packet the player sent.
func (s *switchSession) noteSkin(payload []byte) {
	var pk packet.PlayerSkin
	if decodeInto(&pk, payload) != nil || !loginSkin(&pk.Skin) {
		return
	}
	s.worn.Store(&pk.Skin)
	s.log.Info("network: skin changed in game", "skinId", pk.Skin.SkinID, "size", fmt.Sprintf("%dx%d", pk.Skin.SkinImageWidth, pk.Skin.SkinImageHeight))
}

// loginSkin reports whether a login may carry sk: servers refuse one whose images or JSON are off.
func loginSkin(sk *protocol.Skin) bool {
	image := func(b []byte, w, h uint32) bool { return uint64(len(b)) == uint64(w)*uint64(h)*4 }
	for _, a := range sk.Animations {
		if !image(a.ImageData, a.ImageWidth, a.ImageHeight) || a.AnimationType > 3 {
			return false
		}
	}
	var patch map[string]any
	return sk.SkinID != "" && len(sk.SkinData) > 0 && image(sk.SkinData, sk.SkinImageWidth, sk.SkinImageHeight) &&
		image(sk.CapeData, sk.CapeImageWidth, sk.CapeImageHeight) && json.Unmarshal(sk.SkinResourcePatch, &patch) == nil &&
		(len(sk.SkinGeometry) == 0 || json.Unmarshal(sk.SkinGeometry, &patch) == nil)
}

// personaPieceNames are the login's names of protocol.PieceType*.
var personaPieceNames = [...]string{"persona_unknown", "persona_skeleton", "persona_body", "persona_skin", "persona_bottom",
	"persona_feet", "persona_dress", "persona_top", "persona_high_pants", "persona_hand", "persona_outerwear",
	"persona_facial_hair", "persona_mouth", "persona_eyes", "persona_hair", "persona_hood", "persona_back",
	"persona_face_accessory", "persona_head", "persona_legs", "persona_left_leg", "persona_right_leg", "persona_arms",
	"persona_left_arm", "persona_right_arm", "persona_capes", "persona_classic_skin", "persona_emote", "persona_coco", "unsupported"}

// wearSkin puts sk in a login's client data.
func wearSkin(cd *login.ClientData, sk *protocol.Skin) {
	b64 := base64.StdEncoding.EncodeToString
	argb := func(c color.RGBA) string { return fmt.Sprintf("#%02x%02x%02x%02x", c.A, c.R, c.G, c.B) }
	if len(cd.SkinColour) == len("#rrggbb") { // as this client's own login writes it
		cd.SkinColour = fmt.Sprintf("#%02x%02x%02x", sk.SkinColour.R, sk.SkinColour.G, sk.SkinColour.B)
	} else {
		cd.SkinColour = argb(sk.SkinColour)
	}
	cd.SkinID, cd.SkinResourcePatch = sk.SkinID, b64(sk.SkinResourcePatch)
	cd.SkinImageWidth, cd.SkinImageHeight, cd.SkinData = int(sk.SkinImageWidth), int(sk.SkinImageHeight), b64(sk.SkinData)
	cd.CapeID, cd.CapeImageWidth, cd.CapeImageHeight, cd.CapeData = sk.CapeID, int(sk.CapeImageWidth), int(sk.CapeImageHeight), b64(sk.CapeData)
	cd.SkinGeometry, cd.SkinGeometryVersion = b64(sk.SkinGeometry), b64(sk.GeometryDataEngineVersion)
	cd.SkinAnimationData = b64(sk.AnimationData)
	cd.PremiumSkin, cd.PersonaSkin, cd.CapeOnClassicSkin, cd.OverrideSkin = sk.PremiumSkin, sk.PersonaSkin, sk.PersonaCapeOnClassicSkin, sk.OverrideAppearance
	cd.ProfileHash = sk.ProfileHash
	cd.ArmSize = "wide"
	if sk.ArmSize == protocol.ArmSizeSlim {
		cd.ArmSize = "slim"
	}
	cd.AnimatedImageData = make([]login.SkinAnimation, 0, len(sk.Animations))
	for _, a := range sk.Animations {
		cd.AnimatedImageData = append(cd.AnimatedImageData, login.SkinAnimation{Frames: float64(a.FrameCount), Image: b64(a.ImageData),
			ImageWidth: int(a.ImageWidth), ImageHeight: int(a.ImageHeight), Type: int(a.AnimationType), AnimationExpression: int(min(a.ExpressionType, math.MaxInt32))})
	}
	cd.PersonaPieces = make([]login.PersonaPiece, 0, len(sk.PersonaPieces))
	for _, p := range sk.PersonaPieces {
		name := personaPieceNames[0]
		if int(p.PieceType) < len(personaPieceNames) {
			name = personaPieceNames[p.PieceType]
		}
		cd.PersonaPieces = append(cd.PersonaPieces, login.PersonaPiece{Default: p.Default, PackID: p.PackID.String(), PieceID: p.PieceID, PieceType: name, ProductID: p.ProductID})
	}
	cd.PieceTintColours = make([]login.PersonaPieceTintColour, 0, len(sk.PieceTintColours))
	for _, t := range sk.PieceTintColours {
		out := login.PersonaPieceTintColour{PieceType: t.PieceType}
		for i, c := range t.Colours {
			out.Colours[i] = argb(c)
		}
		cd.PieceTintColours = append(cd.PieceTintColours, out)
	}
}
