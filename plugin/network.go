package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Permission nodes, messages to servers, other plugins, and timers.

// HasPermission reports whether the player has a permission, such as "queue.skip". Admins have all;
// others get theirs from [permissions] in beacon.toml and from SetPermission.
func (p *Player) HasPermission(permission string) bool {
	var r struct {
		Allowed bool `json:"allowed"`
	}
	if err := p.b.do("proxy.has_permission", args{"xuid": p.XUID, "permission": permission}, &r); err != nil {
		p.b.Log.Warn("can't check a permission", "permission", permission, "player", p.Name, "err", err)
	}
	return r.Allowed
}

// SetPermission gives the player a permission or takes it away, until they leave or the plugin stops.
// "queue.*" stands for all that start with it. Call it in OnLogin to have it in place when they join.
func (p *Player) SetPermission(permission string, allowed bool) error {
	return p.b.do("proxy.set_permission", args{"xuid": p.XUID, "permission": permission, "allow": allowed}, nil)
}

// UnsetPermission undoes SetPermission.
func (p *Player) UnsetPermission(permission string) error {
	return p.b.do("proxy.set_permission", args{"xuid": p.XUID, "permission": permission}, nil)
}

// MessageEvent is a message from a server, sent on one player's connection.
type MessageEvent struct {
	PlayerEvent
	Channel string `json:"channel"`
	Data    []byte `json:"data"`
}

// OnMessage is called for a server's messages on a channel. The server sends them to a player as the
// game's ScriptMessage packet; channel is its identifier and starts with "beacon:". Beacon takes them
// out, so the player's game never sees them, nor can it send any.
func (b *Beacon) OnMessage(channel string, f func(e *MessageEvent)) {
	listen(b, "message", func(e *MessageEvent) {
		if e.Channel == channel {
			f(e)
		}
	}, nil)
}

// SendMessage sends the player's server a message, as a ScriptMessage packet of that player.
func (p *Player) SendMessage(channel string, data []byte) error {
	return p.b.do("proxy.send_message", args{"xuid": p.XUID, "channel": channel, "data": data}, nil)
}

// SendToServer is Player.SendMessage by any player on the server. With nobody there it is an Error with
// ErrNoPlayer.
func (b *Beacon) SendToServer(server, channel string, data []byte) error {
	return b.do("proxy.send_message", args{"server": server, "channel": channel, "data": data}, nil)
}

// Info is one of Beacon's plugins.
type Info struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Running bool   `json:"running"`
}

// Plugins are Beacon's plugins, this one included.
func (b *Beacon) Plugins() ([]Info, error) {
	var r struct {
		Plugins []Info `json:"plugins"`
	}
	err := b.do("plugin.list", args{}, &r)
	return r.Plugins, err
}

// Request is another plugin's Call.
type Request struct {
	// From is the plugin that asks.
	From   string
	params json.RawMessage
}

// Params reads what the other plugin sent into v.
func (r *Request) Params(v any) error { return json.Unmarshal(r.params, v) }

// Serve answers other plugins' calls of method. What f returns goes back to them as JSON.
func (b *Beacon) Serve(method string, f func(r *Request) (any, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.serves[method] = f
}

// Call asks another plugin for method and reads its answer into result (nil for none). Name the plugin
// under depends in plugin.toml to have it started first.
func (b *Beacon) Call(ctx context.Context, plugin, method string, params, result any) error {
	var r struct {
		Result json.RawMessage `json:"result"`
	}
	if err := b.Request(ctx, "plugin.call", args{"plugin": plugin, "method": method, "params": params}, &r); err != nil {
		return err
	}
	if result == nil || len(r.Result) == 0 {
		return nil
	}
	return json.Unmarshal(r.Result, result)
}

func (b *Beacon) serveCall(params json.RawMessage) any {
	var a struct {
		From   string          `json:"from"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	_ = json.Unmarshal(params, &a)
	b.mu.Lock()
	f := b.serves[a.Method]
	b.mu.Unlock()
	var out any
	err := fmt.Errorf("plugin %s has no method %q", b.Name, a.Method)
	if f != nil {
		err = errors.New("plugin " + b.Name + " failed") // what stays if f panics
		b.safely("Serve "+a.Method, func() { out, err = f(&Request{a.From, a.Params}) })
	}
	if err != nil {
		return args{"error": err.Error()}
	}
	return args{"result": out}
}

// After runs f once after d, unless stop is called or the plugin stops first.
func (b *Beacon) After(d time.Duration, f func()) (stop func()) {
	ctx, cancel := context.WithCancel(b.Context)
	go func() {
		defer cancel()
		select {
		case <-ctx.Done():
		case <-time.After(d):
			b.safely("After", f)
		}
	}()
	return cancel
}

// Every runs f every d until stop is called or the plugin stops. A run that takes longer than d delays
// the next.
func (b *Beacon) Every(d time.Duration, f func()) (stop func()) {
	ctx, cancel := context.WithCancel(b.Context)
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				b.safely("Every", f)
			}
		}
	}()
	return cancel
}

// safely runs f; a panic goes to the log.
func (b *Beacon) safely(where string, f func()) {
	defer func() {
		if r := recover(); r != nil {
			b.Log.Error("the plugin panicked", "in", where, "panic", fmt.Sprint(r))
		}
	}()
	f()
}
