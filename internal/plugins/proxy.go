package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

// Plugin API 3, proxy.*: what a plugin asks of Beacon about any player, server or command.

// ServerDef is a server a plugin adds (proxy.add_server).
type ServerDef struct {
	Name       string `json:"name"`
	Address    string `json:"address"`
	Transport  string `json:"transport,omitempty"`
	Forwarding string `json:"forwarding,omitempty"`
}

// ProxyHost is what Beacon gives plugins for proxy.*. A Host without it answers "unsupported".
type ProxyHost interface {
	// Network is the running network, nil while Beacon starts.
	Network() *bridge.Network
	AddServer(plugin string, s ServerDef) error
	RemoveServer(plugin, name string) error
	// Console runs a console command and returns what it says.
	Console(line string) []string
	// ServePlayer serves a player a plugin brings in (player.open) until they leave.
	ServePlayer(c bridge.LocalConn)
}

func (m *Manager) network() *bridge.Network {
	if h, ok := m.Host.(ProxyHost); ok {
		return h.Network()
	}
	return nil
}

var errStarting = &rpcError{Code: codeFailed, Message: "Beacon is still starting: its servers are not ready"}

// inline are the requests that never wait for anything: they run one after the other, in the
// order they were sent. The rest run side by side.
var inline = map[string]bool{
	"events.subscribe": true, "backends.list": true, "log": true, "player.ping": true,
	"players.join": true, "players.leave": true, "players.switch": true,
	"proxy.register_command": true, "proxy.unregister_command": true,
	"proxy.info": true, "proxy.players": true, "proxy.player": true, "proxy.servers": true,
	"proxy.message": true, "proxy.title": true, "proxy.toast": true, "proxy.broadcast": true,
	"proxy.packet": true, "proxy.kick": true, "proxy.transfer": true,
	"proxy.ban": true, "proxy.unban": true, "proxy.register_route": true,
	"proxy.has_permission": true, "proxy.set_permission": true, "proxy.send_message": true,
	"plugin.list": true, "plugin.ready": true,
}

func (p *plugin) handleProxy(c *rpcConn, method string, params json.RawMessage) (any, error) {
	h, ok := p.m.Host.(ProxyHost)
	if !ok {
		return nil, &rpcError{Code: codeUnsupported, Message: ErrUnsupported.Error()}
	}
	if !p.has(PermProxy) {
		return nil, &rpcError{Code: codeDenied, Message: "this plugin does not have the permission " + PermProxy}
	}
	var a struct {
		XUID    string          `json:"xuid"`
		Name    string          `json:"name"`
		Lines   []string        `json:"lines"`
		Message string          `json:"message"`
		Reason  string          `json:"reason"`
		Server  string          `json:"server"`
		Address string          `json:"address"`
		Line    string          `json:"line"`
		To      string          `json:"to"`
		ID      uint32          `json:"id"`
		Payload []byte          `json:"payload"`
		Form    json.RawMessage `json:"form"`
		By      string          `json:"by"`
		Seconds int64           `json:"seconds"`
		Path    string          `json:"path"`
		// Permission and Allow are for permissions, Channel and Data for messages to servers.
		Permission string `json:"permission"`
		Allow      *bool  `json:"allow"`
		Channel    string `json:"channel"`
		Data       []byte `json:"data"`
	}
	switch method { // those that work before the servers are ready
	case "events.subscribe":
		return nil, p.subscribe(c, params)
	case "proxy.register_command":
		return nil, p.registerCommand(c, params)
	}
	if len(params) > 0 && method != "proxy.title" && method != "proxy.toast" {
		if err := json.Unmarshal(params, &a); err != nil {
			return nil, badParams(err)
		}
	}
	if method == "proxy.unregister_command" {
		return nil, p.unregisterCommand(a.Name)
	}
	if method == "proxy.register_route" {
		return nil, p.registerRoute(c, a.Path)
	}
	n := h.Network()
	if n == nil {
		return nil, errStarting
	}
	switch method {
	case "proxy.info":
		return fields{"version": h.(Host).Version(), "players": bridge.NetworkPlayers(), "first_server": n.DefaultServer(), "ready": true}, nil
	case "proxy.players":
		return fields{"players": n.PlayerInfos()}, nil
	case "proxy.player":
		for _, q := range n.PlayerInfos() {
			if a.XUID != "" && q.XUID == a.XUID || a.XUID == "" && equalName(q.Name, a.Name) {
				return fields{"player": q}, nil
			}
		}
		return nil, notHere(bridge.ErrNotHere)
	case "proxy.servers":
		on := map[string]int{}
		for _, q := range n.PlayerInfos() {
			on[q.Server]++
		}
		out := []fields{}
		for _, b := range h.(Host).Backends() {
			out = append(out, fields{"name": b.Name, "address": b.Address, "transport": b.Transport, "forwarding": b.Forwarding,
				"java_native": b.JavaNative, "players": on[b.Name]})
		}
		return fields{"servers": out}, nil
	case "proxy.server_up":
		up, err := n.ServerUp(a.Server)
		return fields{"up": up}, err
	case "proxy.message":
		return nil, notHere(n.Say(a.XUID, withLine(a.Lines, a.Message)...))
	case "proxy.broadcast":
		sent := 0
		for _, q := range n.PlayerInfos() {
			if (a.Server == "" || equalName(q.Server, a.Server)) && n.Say(q.XUID, withLine(a.Lines, a.Message)...) == nil {
				sent++
			}
		}
		return fields{"players": sent}, nil
	case "proxy.title":
		var t struct {
			XUID string `json:"xuid"`
			bridge.Title
		}
		if err := json.Unmarshal(params, &t); err != nil {
			return nil, badParams(err)
		}
		return nil, notHere(n.ShowTitle(t.XUID, t.Title))
	case "proxy.toast":
		var t struct {
			XUID    string `json:"xuid"`
			Title   string `json:"title"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(params, &t); err != nil {
			return nil, badParams(err)
		}
		return nil, notHere(n.Toast(t.XUID, t.Title, t.Message))
	case "proxy.kick":
		return nil, notHere(n.KickPlayer(a.XUID, a.Reason))
	case "proxy.ban":
		if a.XUID == "" {
			return nil, badParams(errors.New("xuid is missing"))
		}
		if a.By == "" {
			a.By = p.name
		}
		return nil, n.Ban(a.XUID, a.Name, a.By, a.Reason, time.Duration(a.Seconds)*time.Second)
	case "proxy.unban":
		was, err := n.Unban(a.XUID)
		return fields{"was_banned": was}, err
	case "proxy.has_permission":
		return fields{"allowed": p.m.Allowed(a.XUID, n.Role(a.XUID), a.Permission)}, nil
	case "proxy.set_permission":
		return nil, p.setPermission(a.XUID, a.Permission, a.Allow)
	case "proxy.send_message":
		if a.Server == "" {
			return nil, notHere(n.SendMessage(a.XUID, a.Channel, a.Data))
		}
		for _, q := range n.PlayerInfos() { // any player's connection to that server does
			if !equalName(q.Server, a.Server) {
				continue
			}
			if err := n.SendMessage(q.XUID, a.Channel, a.Data); err == nil || !errors.Is(err, bridge.ErrNotHere) && !errors.Is(err, bridge.ErrNeedsRelay) {
				return nil, err
			}
		}
		return nil, &rpcError{Code: codeNoPlayer, Message: "nobody is on " + a.Server + ": a message needs a player there"}
	case "proxy.connect":
		return nil, notHere(n.Connect(a.XUID, a.Server))
	case "proxy.transfer":
		return nil, notHere(n.TransferPlayer(a.XUID, a.Address))
	case "proxy.packet":
		if a.To != "client" && a.To != "server" {
			return nil, badParams(errors.New(`to: use "client" or "server"`))
		}
		return nil, notHere(n.SendPacket(a.XUID, a.To == "client", a.ID, a.Payload))
	case "proxy.form":
		if len(a.Form) == 0 {
			return nil, badParams(errors.New("form is missing"))
		}
		answer, err := n.Form(a.XUID, a.Form)
		if err != nil {
			return nil, notHere(err)
		}
		if answer == nil {
			return fields{"closed": true}, nil
		}
		return fields{"answer": answer}, nil
	case "proxy.command":
		return fields{"lines": h.Console(a.Line)}, nil
	case "proxy.add_server":
		var s ServerDef
		if err := json.Unmarshal(params, &s); err != nil {
			return nil, badParams(err)
		}
		return nil, h.AddServer(p.name, s)
	case "proxy.remove_server":
		return nil, h.RemoveServer(p.name, a.Name)
	}
	return nil, &rpcError{Code: codeNoMethod, Message: fmt.Sprintf("no method %s", method)}
}

func equalName(a, b string) bool { return strings.EqualFold(a, b) }

// openPlayer serves a connection that starts with player.open: a player the plugin brings in, as
// Geyser does behind Velocity. After the answer line both ways carry Bedrock packet batches, each
// after its length (bridge.NewSocketConn), uncompressed and unencrypted, starting with the
// player's Login. Beacon serves them as any other player.
func (p *plugin) openPlayer(ctx context.Context, c net.Conn, br *bufio.Reader, m message, secret string) {
	defer c.Close()
	answer := func(e *rpcError) {
		out := message{JSONRPC: "2.0", ID: m.ID, Error: e}
		if e == nil {
			out.Result = json.RawMessage(`{}`)
		}
		b, _ := json.Marshal(out)
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, _ = c.Write(append(b, '\n'))
	}
	var a struct {
		Secret  string `json:"secret"`
		Name    string `json:"name"`
		Address string `json:"address"`
		Server  string `json:"server"`
		Edition string `json:"edition"`
		// Proxied: a Java proxy (Velocity) in front answers /server, /send and /glist, and
		// checks bans and mutes.
		Proxied bool `json:"proxied"`
		// Incoming is the player.incoming connection this player is, translated (versions.go).
		Incoming string `json:"incoming"`
		// Connection is the plugin's own name for this connection. With one, Beacon asks the plugin
		// to send the player to a server that speaks their own game (player.transfer).
		Connection string `json:"connection"`
	}
	if err := json.Unmarshal(m.Params, &a); err != nil {
		answer(&rpcError{Code: codeInvalidParams, Message: err.Error()})
		return
	}
	if !secretEqual(a.Secret, secret) {
		p.log().Warn("plugins: a player connection gave the wrong secret", "from", c.RemoteAddr())
		answer(&rpcError{Code: codeUnauthorized, Message: "wrong secret"})
		return
	}
	h, ok := p.m.Host.(ProxyHost)
	switch {
	case !ok:
		answer(&rpcError{Code: codeUnsupported, Message: ErrUnsupported.Error()})
		return
	case !p.has(PermSignLogins):
		answer(&rpcError{Code: codeDenied, Message: "this plugin may not log players in (permission " + PermSignLogins + ")"})
		return
	case h.Network() == nil:
		answer(errStarting)
		return
	}
	answer(nil)
	_ = c.SetReadDeadline(time.Time{})
	stop := context.AfterFunc(ctx, func() { _ = c.Close() }) // the plugin's run ended
	defer stop()
	lp := bridge.LocalPlayer{Server: a.Server, Name: a.Name, Address: a.Address, Edition: a.Edition, Plugin: p.name, JavaProxied: a.Proxied}
	if o, ok := p.origins.Load(a.Incoming); ok {
		lp.Origin, _ = o.(*bridge.Origin)
	}
	if a.Connection != "" {
		ms := new(atomic.Int64)
		p.pings.Store(a.Connection, ms)
		defer p.pings.CompareAndDelete(a.Connection, ms)
		lp.Ping = func() time.Duration { return time.Duration(ms.Load()) * time.Millisecond }
		lp.JavaTransfer = func(address string) error {
			p.mu.Lock()
			rc := p.conn
			p.mu.Unlock()
			if rc == nil {
				return errClosed
			}
			_, err := rc.ask("player.transfer", fields{"connection": a.Connection, "address": address}, 5*time.Second)
			return err
		}
	}
	if lp.Origin != nil {
		lp.Ping = lp.Origin.Ping // of the game's connection, which is Beacon's own
	}
	h.ServePlayer(bridge.NewSocketConn(c, br, lp))
}

func withLine(lines []string, line string) []string {
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// notHere gives an unknown player and one Beacon can't reach their own error codes.
func notHere(err error) error {
	switch {
	case errors.Is(err, bridge.ErrNotHere):
		return &rpcError{Code: codeNoPlayer, Message: err.Error()}
	case errors.Is(err, bridge.ErrNeedsRelay):
		return &rpcError{Code: codeUnsupported, Message: err.Error()}
	}
	return err
}
