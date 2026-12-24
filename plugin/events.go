package plugin

import (
	"encoding/json"
	"slices"
)

// Events. Register handlers in setup, or later. Several handlers of one event run in order, each
// seeing what those before it changed. Beacon waits for the events that decide something (a few
// seconds at most, half a second for packets): do long work in a goroutine.

// eventHandlers are the handlers of one event.
type eventHandlers struct {
	fs  []func(any)
	run func(json.RawMessage) any
}

type binder interface{ bind(*Beacon) }

type none struct{}

// SetPriority sets which plugin is asked first about an event: the higher number (0 if not set).
// It counts for the events registered after it.
func (b *Beacon) SetPriority(p int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.priority = p
}

// on adds a handler of the event called key, and reports whether it is its first. answer is what
// Beacon is told after the handlers ran, nil for nothing.
func on[E any](b *Beacon, key string, f func(*E), answer func(*E) any) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.events[key]
	first := h == nil
	if first {
		h = &eventHandlers{}
		h.run = func(params json.RawMessage) any {
			e := new(E)
			if err := json.Unmarshal(params, e); err != nil {
				b.Log.Error("can't read an event", "event", key, "err", err)
				return none{}
			}
			if x, ok := any(e).(binder); ok {
				x.bind(b)
			}
			b.mu.Lock()
			fs := h.fs
			b.mu.Unlock()
			for _, f := range fs {
				f(e)
			}
			if answer == nil {
				return none{}
			}
			return answer(e)
		}
		b.events[key] = h
	}
	h.fs = append(slices.Clone(h.fs), func(e any) { f(e.(*E)) })
	return first
}

type eventWant struct {
	Event    string   `json:"event"`
	Priority int      `json:"priority,omitempty"`
	Observe  bool     `json:"observe,omitempty"`
	Packets  []uint32 `json:"packets,omitempty"`
	From     string   `json:"from,omitempty"`
}

// subscribe asks Beacon for an event, once setup is done.
func (b *Beacon) subscribe(w eventWant) {
	b.mu.Lock()
	w.Priority = b.priority
	if !b.ready {
		b.pending = append(b.pending, w)
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	go func() { // a handler may register another: its answer must not wait for this one
		if err := b.do("events.subscribe", map[string]any{"events": []eventWant{w}}, nil); err != nil {
			b.Log.Error("can't subscribe to an event", "event", w.Event, "err", err)
		}
	}()
}

func listen[E any](b *Beacon, name string, f func(*E), answer func(*E) any) {
	if on(b, "event."+name, f, answer) {
		b.subscribe(eventWant{Event: name})
	}
}

// PlayerEvent is part of every event about a player.
type PlayerEvent struct {
	Player *Player `json:"player"`
}

func (e *PlayerEvent) bind(b *Beacon) {
	if e.Player == nil {
		e.Player = &Player{}
	}
	e.Player.b = b
}

// OnJoin is called when a player is on the network.
func (b *Beacon) OnJoin(f func(p *Player)) {
	listen(b, "join", func(e *PlayerEvent) { f(e.Player) }, nil)
}

// OnLeave is called when a player left the network.
func (b *Beacon) OnLeave(f func(p *Player)) {
	listen(b, "leave", func(e *PlayerEvent) { f(e.Player) }, nil)
}

type switchedEvent struct {
	PlayerEvent
	From string `json:"from"`
}

// OnSwitch is called when a player has moved to another server: p.Server, from is the old one.
func (b *Beacon) OnSwitch(f func(p *Player, from string)) {
	listen(b, "switch", func(e *switchedEvent) { f(e.Player, e.From) }, nil)
}

type refusal struct {
	denied  bool
	message string
}

// Deny stops it. The message is what the player reads; it may be empty.
func (r *refusal) Deny(message string) { r.denied, r.message = true, message }

// Denied reports whether a handler has called Deny.
func (r *refusal) Denied() bool { return r.denied }

func (r *refusal) no() any { return map[string]any{"allow": false, "message": r.message} }

// LoginEvent is a player who wants to join, already past Beacon's own checks (bans, closed network).
type LoginEvent struct {
	PlayerEvent
	refusal
}

// OnLogin may refuse a player with e.Deny.
func (b *Beacon) OnLogin(f func(e *LoginEvent)) {
	listen(b, "login", f, func(e *LoginEvent) any {
		if e.denied {
			return e.no()
		}
		return none{}
	})
}

// ChooseServerEvent picks the server a player joins first.
type ChooseServerEvent struct {
	PlayerEvent
	// Servers is the order Beacon would try.
	Servers []string `json:"servers"`
	// Server is the one to try first; empty for Beacon's order.
	Server string `json:"server"`
}

// OnChooseServer may set e.Server.
func (b *Beacon) OnChooseServer(f func(e *ChooseServerEvent)) {
	listen(b, "choose_server", f, func(e *ChooseServerEvent) any { return map[string]any{"server": e.Server} })
}

// BeforeSwitchEvent is a player about to move to another server.
type BeforeSwitchEvent struct {
	PlayerEvent
	refusal
	// Server is where they go; it can be changed.
	Server string `json:"server"`
	// Reason is why their server let them go, empty when they or someone else asked for the move.
	Reason string `json:"reason"`
}

// OnBeforeSwitch may stop the move with e.Deny or change e.Server.
func (b *Beacon) OnBeforeSwitch(f func(e *BeforeSwitchEvent)) {
	listen(b, "before_switch", f, func(e *BeforeSwitchEvent) any {
		if e.denied {
			return e.no()
		}
		return map[string]any{"server": e.Server}
	})
}

// KickedEvent is a player whose server kicked them or went down.
type KickedEvent struct {
	PlayerEvent
	Server string `json:"server"`
	Reason string `json:"reason"`
	// Next are the servers Beacon would try.
	Next []string `json:"next"`
	// MoveTo is the server to try first; Disconnect, if set, disconnects them with that message.
	// Leave both empty for what Beacon does by itself.
	MoveTo     string `json:"-"`
	Disconnect string `json:"-"`
}

// OnKicked may set e.MoveTo or e.Disconnect.
func (b *Beacon) OnKicked(f func(e *KickedEvent)) {
	listen(b, "kicked", f, func(e *KickedEvent) any {
		return map[string]any{"server": e.MoveTo, "disconnect": e.Disconnect}
	})
}

// ChatEvent is a line of chat on its way to the player's server.
type ChatEvent struct {
	PlayerEvent
	// Message can be changed.
	Message   string `json:"message"`
	Cancelled bool   `json:"-"`
}

// OnChat may change e.Message or set e.Cancelled.
func (b *Beacon) OnChat(f func(e *ChatEvent)) {
	listen(b, "chat", f, func(e *ChatEvent) any {
		return map[string]any{"allow": !e.Cancelled, "message": e.Message}
	})
}

// CommandEvent is any command a player typed: Beacon's, a plugin's or their server's.
type CommandEvent struct {
	PlayerEvent
	// Line is the command with its slash. It can be changed.
	Line      string `json:"line"`
	Cancelled bool   `json:"-"`
}

// OnCommand may change e.Line or set e.Cancelled. For a command of your own use Command.
func (b *Beacon) OnCommand(f func(e *CommandEvent)) {
	listen(b, "command", f, func(e *CommandEvent) any {
		return map[string]any{"allow": !e.Cancelled, "line": e.Line}
	})
}

// ServerListEvent is Beacon's entry in a player's server list.
type ServerListEvent struct {
	Name       string `json:"name"`
	Level      string `json:"level"`
	Players    int    `json:"players"`
	MaxPlayers int    `json:"max_players"`
}

// OnServerList may change what the server list shows.
func (b *Beacon) OnServerList(f func(e *ServerListEvent)) {
	listen(b, "server_list", f, func(e *ServerListEvent) any { return e })
}

// OnConfig is called when the plugin's settings changed with a reload: read them again with Config.
// Without it, new settings come with the plugin's next start.
func (b *Beacon) OnConfig(f func()) {
	type event struct{}
	listen(b, "config", func(*event) { f() }, nil)
}

// OnReload is called when the owner reloads Beacon, whether or not beacon.toml changed: for files
// of the plugin's own.
func (b *Beacon) OnReload(f func()) {
	type event struct{}
	listen(b, "reload", func(*event) { f() }, nil)
}

// OnServers is called when Beacon's servers changed.
func (b *Beacon) OnServers(f func()) {
	type event struct{}
	on(b, "backends.changed", func(*event) { f() }, nil) // Beacon tells every plugin
}

// From is whose packet it is.
type From string

const (
	FromClient From = "client"
	FromServer From = "server"
)

// PacketEvent is a packet between a player and their server.
type PacketEvent struct {
	XUID string `json:"xuid"`
	From From   `json:"from"`
	ID   uint32 `json:"id"`
	// Payload is the packet after its header, in the protocol version Beacon speaks.
	Payload []byte `json:"payload"`

	drop, changed bool
	b             *Beacon
}

func (e *PacketEvent) bind(b *Beacon) { e.b = b }

// Drop keeps the packet from going on.
func (e *PacketEvent) Drop() { e.drop = true }

// Replace sends payload on instead.
func (e *PacketEvent) Replace(payload []byte) { e.Payload, e.changed = payload, true }

// Player asks Beacon for the player.
func (e *PacketEvent) Player() (*Player, error) { return e.b.PlayerByXUID(e.XUID) }

// OnPackets is called for each packet with one of ids, which waits for f: subscribe to no more than
// you need. Packets that only have to be looked at are better with WatchPackets.
func (b *Beacon) OnPackets(from From, ids []uint32, f func(e *PacketEvent)) {
	b.onPackets("event.packet", from, ids, f)
}

// WatchPackets is OnPackets for packets that can't be changed; nothing waits for f.
func (b *Beacon) WatchPackets(from From, ids []uint32, f func(e *PacketEvent)) {
	b.onPackets("event.packet.watch", from, ids, f)
}

type packetKey struct {
	key  string
	from From
	id   uint32
}

func (b *Beacon) onPackets(key string, from From, ids []uint32, f func(e *PacketEvent)) {
	ids = slices.Clone(ids)
	on(b, key, func(e *PacketEvent) {
		if e.From == from && slices.Contains(ids, e.ID) && !e.drop {
			f(e)
		}
	}, func(e *PacketEvent) any {
		switch {
		case e.drop:
			return map[string]any{"drop": true}
		case e.changed:
			if e.Payload == nil {
				e.Payload = []byte{}
			}
			return map[string]any{"payload": e.Payload}
		}
		return none{}
	})
	var fresh []uint32 // Beacon asks once for each time an id was asked for
	b.mu.Lock()
	for _, id := range ids {
		if k := (packetKey{key, from, id}); !b.packets[k] {
			b.packets[k] = true
			fresh = append(fresh, id)
		}
	}
	b.mu.Unlock()
	if len(fresh) > 0 {
		b.subscribe(eventWant{Event: "packet", Observe: key != "event.packet", Packets: fresh, From: string(from)})
	}
}
