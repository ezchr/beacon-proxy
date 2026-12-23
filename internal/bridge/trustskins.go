package bridge

import (
	"sync/atomic"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// TrustSkins makes the skins of other players trusted for every player (trust-skins in the config).
// BDS marks a custom skin (an image a player imported) as not trusted, and clients with "Only Allow
// Trusted Skins" on, which is their default, draw such a player with a default skin.
var TrustSkins atomic.Bool

// trustSkins returns the PlayerList or PlayerSkin packet with its skins trusted, or raw itself if
// there is nothing to change.
func trustSkins(raw []byte) []byte {
	id, payload, err := splitPacket(raw)
	if err != nil {
		return raw
	}
	trust := func(s *protocol.Skin) bool {
		if t, ok := s.Trusted.Value(); ok && t {
			return false
		}
		s.Trusted = protocol.Option(true)
		return true
	}
	switch id {
	case packet.IDPlayerList:
		var pk packet.PlayerList
		if decodeInto(&pk, payload) != nil {
			return raw
		}
		changed := false
		for i := range pk.Entries {
			if pk.Entries[i].ActionType == protocol.PlayerListActionAdd {
				changed = trust(&pk.Entries[i].Skin) || changed
			}
		}
		if changed {
			return withSub(raw, encodePacket(&pk))
		}
	case packet.IDPlayerSkin:
		var pk packet.PlayerSkin
		if decodeInto(&pk, payload) == nil && trust(&pk.Skin) {
			return withSub(raw, encodePacket(&pk))
		}
	}
	return raw
}
