package bridge

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Messages between plugins and servers are the game's ScriptMessage packets on a player's connection,
// like Velocity's plugin messages. Beacon takes every one whose identifier starts with MessagePrefix
// out of the connection: a player's game never sees a server's, and can't send a server one.

// MessagePrefix starts the identifier of every such message.
const MessagePrefix = "beacon:"

func scriptMessage(id uint32, payload []byte) (channel string, data []byte, ok bool) {
	if id != packet.IDScriptMessage {
		return "", nil, false
	}
	var pk packet.ScriptMessage
	if decodeInto(&pk, payload) != nil || !strings.HasPrefix(pk.Identifier, MessagePrefix) {
		return "", nil, false
	}
	return pk.Identifier, pk.Data, true
}

// SendMessage sends a player's server a message.
func (n *Network) SendMessage(xuid, channel string, data []byte) error {
	if !strings.HasPrefix(channel, MessagePrefix) {
		return fmt.Errorf("channel %q: it must start with %q", channel, MessagePrefix)
	}
	var b bytes.Buffer
	(&packet.ScriptMessage{Identifier: channel, Data: data}).Marshal(protocol.NewWriter(&b, 0))
	return n.SendPacket(xuid, false, packet.IDScriptMessage, b.Bytes())
}
