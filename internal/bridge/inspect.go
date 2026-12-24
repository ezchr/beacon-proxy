package bridge

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Inspecting a player: a plugin that checks how players play (an anticheat) gets everything that
// passes between a player and their server, in order, and may drop what the player sends. See
// "Inspecting players" in docs/PLUGINS.md.
//
// What the player had seen when they did something matters more than when Beacon sent it, so every
// batch to an inspected player is followed by a mark: a NetworkStackLatency of Beacon's own. The
// game answers it once it has handled the batch.

// LoginDetails is a verified login before Beacon decided anything about it.
type LoginDetails struct {
	Player PlayerInfo `json:"player"`
	// PlayFabID is the one in the signed token.
	PlayFabID string `json:"playfab_id,omitempty"`
	TitleID   string `json:"title_id,omitempty"`
	// ClientData is what the client says about itself; Login the whole Login packet, header
	// included (empty for a split-screen player).
	ClientData login.ClientData `json:"client_data"`
	Login      []byte           `json:"login,omitempty"`
	// WorldJoin is a join from the Friends tab or an invite, not by address.
	WorldJoin bool `json:"world_join,omitempty"`
	// JoinHost is the host the client asked for when it joined by address, if known.
	JoinHost string `json:"join_host,omitempty"`
	// Nonce says whether a world join's nonce is one the world gave this player: "ok", "wrong", or
	// "" when Beacon does not check.
	Nonce string `json:"nonce,omitempty"`
	// Datacenter: the address is on Beacon's datacenter list.
	Datacenter bool `json:"datacenter,omitempty"`
}

// InspectedPlayer is a player whose inspection starts.
type InspectedPlayer struct {
	LoginDetails
	// Offer is the WebRTC offer of the player's connection, for a NetherNet one.
	Offer string `json:"offer,omitempty"`
	// RuntimeID and UniqueID are the player's own entity on their client.
	RuntimeID uint64 `json:"runtime_id"`
	UniqueID  int64  `json:"unique_id"`
	// FirstPacket is the id of the first packet after the login, CacheStatus the client cache
	// setting it sent; nil when not seen.
	FirstPacket *uint32 `json:"first_packet,omitempty"`
	CacheStatus *bool   `json:"cache_status,omitempty"`
	// Resumed: the player was already playing when the plugin started.
	Resumed bool `json:"resumed,omitempty"`
	InspectedState
}

// InspectedState is where a player is in the game.
type InspectedState struct {
	Server string `json:"on_server,omitempty"`
	// StartGame is their server's StartGame packet, without its header.
	StartGame []byte `json:"start_game,omitempty"`
	// State are the latest packets, header included, that set the player's own game mode,
	// abilities, attributes and effects.
	State [][]byte `json:"state,omitempty"`
}

// Inspection is one player's inspection, by every plugin that inspects. Its methods don't wait,
// except Client. The packets are only valid during a call.
type Inspection interface {
	// Active reports whether a plugin is inspecting the player now.
	Active() bool
	// Batch is the nth batch on its way to the player, followed by mark.
	Batch(n uint64, server string, mark int64, pks [][]byte)
	// Answered is the player's answer to the nth batch's mark, as the client sent it.
	Answered(n uint64, answer int64)
	// Client is a packet of the player's; false drops it.
	Client(id uint32, payload []byte) bool
	// Server is the player arriving on another server. They only see settings drawn from its
	// StartGame.
	Server(name string, startGame []byte)
	// BadPacket is a packet Beacon dropped because a server could not read it.
	BadPacket(what string)
	Close()
}

const maxMarks = 400 // unanswered; a client that never answers

type mark struct {
	n     uint64
	value int64
}

// inspect is a session's side of its Inspection.
type inspect struct {
	Inspection
	rid uint64
	uid int64

	mu    sync.Mutex
	marks []mark // unanswered, oldest first
	sent  uint64
	state InspectedState
	// The latest packets of each kind about the player themselves.
	mode, abilities []byte
	attributes      []byte
	effects         map[int32][]byte
}

func startInspection(s *switchSession) *inspect {
	h := pluginHooks()
	if h == nil {
		return nil
	}
	in := &inspect{rid: s.clientRID, uid: s.clientUID, effects: map[int32][]byte{}}
	s.mu.Lock()
	if s.cur != nil && s.cur.startGame != nil {
		in.state.Server, in.state.StartGame = s.cur.server.Name, packetPayload(s.cur.startGame)
	}
	s.mu.Unlock()
	in.Inspection = h.Inspect(func() InspectedPlayer { return s.inspected() }, in.now)
	return in
}

// inspected describes the session's player.
func (s *switchSession) inspected() InspectedPlayer {
	p := InspectedPlayer{LoginDetails: s.loginDetails, RuntimeID: s.clientRID, UniqueID: s.clientUID}
	p.Player, p.Login = s.playerInfo(), s.client.RawLoginPacket()
	if c, ok := s.conn.(offerer); ok {
		p.Offer = c.RemoteOffer()
	}
	if s.startSeen {
		first := s.startFirst
		p.FirstPacket = &first
	}
	if s.cacheSeen {
		on := s.cacheOn
		p.CacheStatus = &on
	}
	return p
}

// offerer is a connection that kept the client's WebRTC offer (go-nethernet).
type offerer interface{ RemoteOffer() string }

// now is the state a plugin that starts inspecting needs.
func (in *inspect) now() InspectedState {
	in.mu.Lock()
	defer in.mu.Unlock()
	st := in.state
	st.State = nil
	for _, raw := range [][]byte{in.mode, in.abilities, in.attributes} {
		if raw != nil {
			st.State = append(st.State, raw)
		}
	}
	for _, raw := range in.effects {
		st.State = append(st.State, raw)
	}
	return st
}

// batch tells the plugins about a batch to the client and returns it with its mark.
func (in *inspect) batch(server string, pks [][]byte) [][]byte {
	if in == nil {
		return pks
	}
	in.note(pks)
	if !in.Active() {
		return pks
	}
	m := mark{value: int64(rand.Uint32N(1<<31-1)) + 1}
	in.mu.Lock()
	in.sent++
	m.n = in.sent
	in.marks = append(in.marks, m)
	if len(in.marks) > maxMarks {
		in.marks = append(in.marks[:0], in.marks[len(in.marks)-maxMarks:]...)
	}
	in.mu.Unlock()
	in.Batch(m.n, server, m.value, pks) // before it is sent: the answer must come after
	return append(pks, encodePacket(&packet.NetworkStackLatency{Timestamp: m.value, NeedsResponse: true}))
}

// client tells the plugins about a packet of the client's; false: it goes no further.
func (in *inspect) client(id uint32, payload []byte) bool {
	if in == nil {
		return true
	}
	if id == packet.IDNetworkStackLatency {
		var pk packet.NetworkStackLatency
		if decodeInto(&pk, payload) == nil {
			if n := in.answered(pk.Timestamp); n > 0 {
				in.Answered(n, pk.Timestamp)
				return false // the server never asked
			}
		}
	}
	return !in.Active() || in.Client(id, payload)
}

// answered returns the batch whose mark ts answers, 0 for none. The game multiplies it by a million, on PlayStation by
// a thousand; other clients send it back as it was. It answers the marks before it too.
func (in *inspect) answered(ts int64) uint64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	for i, m := range in.marks {
		if ts == m.value*1_000_000 || ts == m.value*1_000 || ts == m.value {
			in.marks = append(in.marks[:0], in.marks[i+1:]...)
			return m.n
		}
	}
	return 0
}

func (in *inspect) server(name string, sg *packet.StartGame) {
	if in == nil {
		return
	}
	payload := packetPayload(sg)
	in.mu.Lock()
	in.state = InspectedState{Server: name, StartGame: payload}
	in.mode, in.abilities, in.attributes = nil, nil, nil
	clear(in.effects)
	in.mu.Unlock()
	if in.Active() {
		in.Server(name, payload)
	}
}

func (in *inspect) end() {
	if in != nil {
		in.Close()
	}
}

// note keeps the packets that set the player's own state.
func (in *inspect) note(pks [][]byte) {
	for _, raw := range pks {
		id, payload, err := splitPacket(raw)
		if err != nil || headerValue(raw)>>10 != 0 {
			continue
		}
		switch id {
		case packet.IDSetPlayerGameType:
			in.keep(&in.mode, raw)
		case packet.IDUpdatePlayerGameType:
			var pk packet.UpdatePlayerGameType
			if decodeInto(&pk, payload) == nil && in.self(pk.PlayerUniqueID) {
				in.keep(&in.mode, raw)
			}
		case packet.IDUpdateAbilities:
			if len(payload) >= 8 && in.self(int64(binary.LittleEndian.Uint64(payload))) {
				in.keep(&in.abilities, raw)
			}
		case packet.IDUpdateAttributes:
			if rid, n := binary.Uvarint(payload); n > 0 && rid == in.rid && bytes.Contains(payload, []byte("minecraft:movement")) {
				in.keep(&in.attributes, raw)
			}
		case packet.IDMobEffect:
			if rid, n := binary.Uvarint(payload); n <= 0 || rid != in.rid {
				continue
			}
			var pk packet.MobEffect
			if decodeInto(&pk, payload) != nil {
				continue
			}
			in.mu.Lock()
			if pk.Operation == packet.MobEffectRemove {
				delete(in.effects, pk.EffectType)
			} else {
				in.effects[pk.EffectType] = bytes.Clone(raw)
			}
			in.mu.Unlock()
		}
	}
}

func (in *inspect) self(uid int64) bool { return uid == in.uid || uid == int64(in.rid) }

func (in *inspect) keep(to *[]byte, raw []byte) {
	raw = bytes.Clone(raw)
	in.mu.Lock()
	*to = raw
	in.mu.Unlock()
}

func packetPayload(pk packet.Packet) []byte {
	_, payload, _ := splitPacket(encodePacket(pk))
	return payload
}

// ---- the login ----

func newLoginDetails(n *Network, cfg Config, id login.IdentityData, cd login.ClientData, raw []byte, proto int32, conn net.Conn, java *LocalPlayer) LoginDetails {
	d := LoginDetails{Player: newInfo(n, cfg, id, cd, proto, conn, java), PlayFabID: id.PlayFabID, TitleID: id.TitleID,
		ClientData: cd, Login: raw, WorldJoin: !cfg.DirectIP, Datacenter: java == nil && dcListed(conn.RemoteAddr())}
	switch {
	case cfg.DirectIP:
		d.JoinHost = joinHostOf(conn.RemoteAddr())
	case cfg.CheckNonce != nil:
		d.Nonce = "wrong"
		if cfg.CheckNonce(id.XUID, cd.Nonce) {
			d.Nonce = "ok"
		}
	}
	return d
}

// checkLogin asks the plugins about a login; a refused one is told msg.
func checkLogin(d LoginDetails) (msg string, refused bool) {
	if h := pluginHooks(); h != nil {
		return h.CheckLogin(d)
	}
	return "", false
}

// loginRefused tells the plugins that a login they were asked about is refused after all.
func loginRefused(d LoginDetails, why string) {
	if h := pluginHooks(); h != nil {
		h.LoginRefused(d.Player, why)
	}
}

// refuseClient tells a client that is not on the network yet why, and gives it time to read it.
func refuseClient(c *proxy.ProxyConn, msg string) {
	_ = c.WritePacket(&packet.Disconnect{Message: msg})
	time.Sleep(time.Second)
}

// Ban bans a player, in Beacon's ban list; seconds 0 has no end. by is who did it.
func (n *Network) Ban(xuid, name, by, reason string, d time.Duration) error {
	e := modEntry{XUID: xuid, Name: name, Reason: reason, By: by, At: time.Now().Unix()}
	if d > 0 {
		e.Until = time.Now().Add(d).Unix()
	}
	m := n.moderation()
	return m.put(m.Bans, xuid, e)
}

// Unban lifts a player's ban, and reports whether there was one.
func (n *Network) Unban(xuid string) (bool, error) {
	m := n.moderation()
	return m.remove(m.Bans, xuid)
}
