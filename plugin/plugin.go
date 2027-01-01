// Package plugin is the library for writing Beacon plugins in Go. A plugin is a program of its own
// that Beacon starts from its plugins folder:
//
//	func main() {
//		plugin.Main(func(b *plugin.Beacon) error {
//			b.OnJoin(func(p *plugin.Player) { p.Message("§aWelcome, " + p.Name) })
//			b.Command(plugin.Command{Name: "hub", Description: "Go to the lobby", Run: func(c *plugin.Call) {
//				if err := c.Player.Connect("lobby"); err != nil {
//					c.Reply("§c" + err.Error())
//				}
//			}})
//			return nil
//		})
//	}
//
// See docs/plugins.md for the plugin's folder and for the protocol underneath, which any language
// can speak.
package plugin

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// APIVersion is the plugin API this library speaks: put it in plugin.toml as api-version.
const APIVersion = 3

// Error is an error Beacon answered with.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// Codes of an Error.
const (
	ErrDenied      = -32001 // the plugin does not have the permission
	ErrUnsupported = -32002 // not possible for this player, or not in this Beacon
	ErrFailed      = -32003
	ErrRefused     = -32005 // Beacon refuses the player; the message is what they read
	ErrNoPlayer    = -32006 // the player is not online
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Beacon is the running Beacon this plugin belongs to.
type Beacon struct {
	// Name and Version are the plugin's, from plugin.toml; BeaconVersion is Beacon's.
	Name, Version, BeaconVersion string
	// DataDir is a folder for the plugin's own files. It survives updates.
	DataDir string
	// Permissions are what the plugin was given.
	Permissions []string
	// Log writes to Beacon's log.
	Log *slog.Logger
	// Context is done when the plugin has to stop.
	Context context.Context

	stop         context.CancelFunc
	addr, secret string
	c            net.Conn
	wmu          sync.Mutex
	seq          atomic.Uint64
	waiting      sync.Map // id -> chan message

	mu       sync.Mutex
	config   json.RawMessage
	priority int
	ready    bool
	events   map[string]*eventHandlers
	packets  map[packetKey]bool
	pending  []eventWant // subscriptions made before setup returned
	commands map[string]func(*Call)
	routes   map[string]http.Handler
	serves   map[string]func(*Request) (any, error)
	onStop   []func()
	conns    map[string]*PlayerConn
	versions *VersionListener // set by TakeOtherVersions
	lines    map[string]chan struct{} // the last event of each player, so that theirs stay in order
}

// Main runs a plugin: it connects to Beacon, calls setup, and returns when Beacon stops the plugin.
// An error of setup ends the program, and Beacon starts it again after a while.
func Main(setup func(b *Beacon) error) {
	if err := Run(context.Background(), setup); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Run is Main without ending the program.
func Run(ctx context.Context, setup func(b *Beacon) error) error {
	addr, secret := os.Getenv("BEACON_PLUGIN_ADDR"), os.Getenv("BEACON_PLUGIN_SECRET")
	if addr == "" || secret == "" {
		return errors.New("this program is a Beacon plugin: put it in a folder of Beacon's plugins folder, with a plugin.toml")
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return fmt.Errorf("connect to Beacon: %w", err)
	}
	defer c.Close()
	b := &Beacon{Context: ctx, stop: cancel, addr: addr, secret: secret, c: c, DataDir: os.Getenv("BEACON_PLUGIN_DATA"),
		events: map[string]*eventHandlers{}, packets: map[packetKey]bool{}, commands: map[string]func(*Call){}, routes: map[string]http.Handler{}, serves: map[string]func(*Request) (any, error){}, conns: map[string]*PlayerConn{}, lines: map[string]chan struct{}{}}
	b.Log = slog.New(logHandler{b: b})
	go b.read()
	var hello struct {
		Name          string          `json:"name"`
		Version       string          `json:"version"`
		BeaconVersion string          `json:"beacon_version"`
		Permissions   []string        `json:"permissions"`
		Config        json.RawMessage `json:"config"`
	}
	if err := b.Request(ctx, "hello", map[string]any{"secret": secret, "api_version": APIVersion}, &hello); err != nil {
		return fmt.Errorf("say hello to Beacon: %w", err)
	}
	b.Name, b.Version, b.BeaconVersion, b.Permissions, b.config = hello.Name, hello.Version, hello.BeaconVersion, hello.Permissions, hello.Config
	if err := setup(b); err != nil {
		return err
	}
	if err := b.begin(); err != nil {
		return err
	}
	<-ctx.Done()
	b.mu.Lock()
	last := b.onStop
	b.mu.Unlock()
	for _, f := range last {
		f()
	}
	return nil
}

// begin sends what setup asked for.
func (b *Beacon) begin() error {
	b.mu.Lock()
	b.ready = true
	wants := b.pending
	b.pending = nil
	b.mu.Unlock()
	if len(wants) > 0 {
		if err := b.Request(b.Context, "events.subscribe", map[string]any{"events": wants}, nil); err != nil {
			return fmt.Errorf("subscribe to events: %w", err)
		}
	}
	return b.Notify("plugin.ready", args{}) // plugins that depend on this one may start
}

// Config reads the plugin's settings, its [plugins.<name>] table in beacon.toml, into v: a struct whose
// fields have json tags with the settings' names. What the table leaves out keeps its value in v.
func (b *Beacon) Config(v any) error {
	b.mu.Lock()
	raw := b.config
	b.mu.Unlock()
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}

// OnStop has f called before the plugin ends.
func (b *Beacon) OnStop(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onStop = append(b.onStop, f)
}

func (b *Beacon) send(m message) error {
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	_, err = b.c.Write(append(raw, '\n'))
	return err
}

// Notify sends Beacon a message without waiting for an answer.
func (b *Beacon) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return b.send(message{Method: method, Params: raw})
}

// Request asks Beacon for method and reads the answer into result (nil for none). It is what
// everything here is made of, and there for methods this library has no function for.
func (b *Beacon) Request(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	id := strconv.FormatUint(b.seq.Add(1), 10)
	ch := make(chan message, 1)
	b.waiting.Store(id, ch)
	defer b.waiting.Delete(id)
	if err := b.send(message{ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if result == nil || len(m.Result) == 0 {
			return nil
		}
		return json.Unmarshal(m.Result, result)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Beacon) do(method string, params, result any) error {
	return b.Request(b.Context, method, params, result)
}

func (b *Beacon) read() {
	defer b.stop() // Beacon went away: it starts the plugin again
	r := bufio.NewReaderSize(b.c, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.Method == "" {
			if ch, ok := b.waiting.LoadAndDelete(string(m.ID)); ok {
				ch.(chan message) <- m
			}
			continue
		}
		if len(m.ID) > 0 { // a question
			go func() {
				raw, _ := json.Marshal(b.answer(m.Method, m.Params))
				_ = b.send(message{ID: m.ID, Result: raw})
			}()
			continue
		}
		b.told(m)
	}
}

// told runs a notification's handlers. Those about one player run one after the other.
func (b *Beacon) told(m message) {
	if m.Method == "shutdown" {
		b.stop()
		return
	}
	var who struct {
		XUID   string `json:"xuid"`
		Player struct {
			XUID string `json:"xuid"`
		} `json:"player"`
	}
	_ = json.Unmarshal(m.Params, &who)
	if m.Method == "event.packet" {
		m.Method = "event.packet.watch" // told, not asked
	}
	key := who.XUID + who.Player.XUID
	b.mu.Lock()
	before, done := b.lines[key], make(chan struct{})
	b.lines[key] = done
	b.mu.Unlock()
	go func() {
		if before != nil {
			<-before
		}
		defer func() {
			close(done)
			b.mu.Lock()
			if b.lines[key] == done {
				delete(b.lines, key)
			}
			b.mu.Unlock()
		}()
		b.answer(m.Method, m.Params)
	}()
}

// answer runs an event's handlers and returns what they made of it.
func (b *Beacon) answer(method string, params json.RawMessage) (out any) {
	out = struct{}{}
	defer func() {
		if r := recover(); r != nil {
			b.Log.Error("the plugin panicked in an event", "event", method, "panic", fmt.Sprint(r))
		}
	}()
	switch method {
	case "event.command_run":
		return b.runCommand(params)
	case "event.plugin_call":
		return b.serveCall(params)
	case "event.http":
		return b.serveRoute(params)
	case "player.transfer":
		return b.transferConn(params)
	case "player.incoming":
		return b.incoming(params)
	case "event.config":
		var c struct {
			Config json.RawMessage `json:"config"`
		}
		if json.Unmarshal(params, &c) == nil {
			b.mu.Lock()
			b.config = c.Config
			b.mu.Unlock()
		}
	}
	b.mu.Lock()
	h := b.events[method]
	b.mu.Unlock()
	if h == nil {
		return out
	}
	return h.run(params)
}

type logHandler struct {
	b     *Beacon
	attrs []slog.Attr
	group string
}

func (h logHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h logHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]any{}
	add := func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Resolve().String()
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		a.Key = h.group + a.Key
		return add(a)
	})
	level := "info"
	switch {
	case r.Level < slog.LevelInfo:
		level = "debug"
	case r.Level >= slog.LevelError:
		level = "error"
	case r.Level >= slog.LevelWarn:
		level = "warn"
	}
	return h.b.Notify("log", map[string]any{"level": level, "msg": r.Message, "attrs": attrs})
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	all := append([]slog.Attr{}, h.attrs...)
	for _, a := range attrs {
		a.Key = h.group + a.Key
		all = append(all, a)
	}
	h.attrs = all
	return h
}

func (h logHandler) WithGroup(name string) slog.Handler {
	h.group += name + "."
	return h
}

// PlayerLogin is who a connection made with OpenPlayer is for.
type PlayerLogin struct {
	// Name and Address are the player's name and where they connected from (ip:port).
	Name, Address string
	// Server is the server they asked for, "" for the usual one.
	Server string
	// From is the RemoteAddr of the connection TakeOtherVersions gave, when this is that player
	// translated: Beacon then checks them as the Bedrock player they are, and fills in Address and
	// Edition.
	From net.Addr
	// Edition is the game they play, "java" if left out.
	Edition string
	// Proxied: a Java proxy (Velocity) in front answers /server, /send and /glist, and checks bans.
	Proxied bool
	// Transfer, when set, sends the player to a server that speaks their own game, at address.
	Transfer func(address string) error
}

// PlayerConn is a player's game connection into Beacon, as Geyser's are into Velocity: the plugin
// speaks Bedrock on it, Beacon does the rest (servers, switches, commands, packs). It carries packet
// batches without compression or encryption: each packet's length as a varuint32, then the packet. The
// first one is the player's Login, signed with a key of the plugin's. Each Write is one batch.
//
// It is a connection gophertunnel can use as it is: register a network whose DialContext returns
// OpenPlayer's, and dial it with the player's identity.
type PlayerConn struct {
	net.Conn
	b        *Beacon
	id       string
	r        *bufio.Reader
	rest     []byte
	wmu      sync.Mutex
	transfer func(string) error
}

// OpenPlayer brings a player onto the network (permission sign-logins). Close the connection when
// they leave; Beacon closes it when it lets them go.
func (b *Beacon) OpenPlayer(ctx context.Context, p PlayerLogin) (*PlayerConn, error) {
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", b.addr)
	if err != nil {
		return nil, err
	}
	pc := &PlayerConn{Conn: c, b: b, r: bufio.NewReaderSize(c, 64<<10), transfer: p.Transfer}
	a := map[string]any{"secret": b.secret, "name": p.Name, "address": p.Address, "server": p.Server, "edition": p.Edition, "proxied": p.Proxied}
	if from, ok := p.From.(*playerAddr); ok {
		a["incoming"] = from.incoming
		if p.Address == "" {
			a["address"] = from.String()
		}
		if p.Edition == "" {
			a["edition"] = "bedrock"
		}
	}
	if p.Transfer != nil {
		pc.id = "c" + strconv.FormatUint(b.seq.Add(1), 10)
		a["connection"] = pc.id
		b.mu.Lock()
		b.conns[pc.id] = pc
		b.mu.Unlock()
	}
	raw, _ := json.Marshal(a)
	line, _ := json.Marshal(message{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "player.open", Params: raw})
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	var m message
	if _, err = c.Write(append(line, '\n')); err == nil {
		if line, err = pc.r.ReadBytes('\n'); err == nil {
			if err = json.Unmarshal(line, &m); err == nil && m.Error != nil {
				err = m.Error
			}
		}
	}
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	return pc, nil
}

// ReadPacket reads the next packet batch from Beacon.
func (c *PlayerConn) ReadPacket() ([]byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(c.r, h[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint32(h[:]))
	_, err := io.ReadFull(c.r, b)
	return b, err
}

// Read reads the batches as a stream.
func (c *PlayerConn) Read(b []byte) (int, error) {
	if len(c.rest) == 0 {
		pk, err := c.ReadPacket()
		if err != nil {
			return 0, err
		}
		c.rest = pk
	}
	n := copy(b, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// Write sends Beacon one packet batch.
func (c *PlayerConn) Write(b []byte) (int, error) {
	out := append(binary.BigEndian.AppendUint32(make([]byte, 0, len(b)+4), uint32(len(b))), b...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.Conn.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

// BatchHeader, DisableEncryption and DisableCompression tell gophertunnel how to use the connection.
func (c *PlayerConn) BatchHeader() []byte      { return nil }
func (c *PlayerConn) DisableEncryption() bool  { return true }
func (c *PlayerConn) DisableCompression() bool { return true }

// Close ends the player's connection.
func (c *PlayerConn) Close() error {
	c.b.mu.Lock()
	delete(c.b.conns, c.id)
	c.b.mu.Unlock()
	return c.Conn.Close()
}

func (b *Beacon) transferConn(params json.RawMessage) any {
	var a struct{ Connection, Address string }
	_ = json.Unmarshal(params, &a)
	b.mu.Lock()
	c := b.conns[a.Connection]
	b.mu.Unlock()
	if c != nil {
		if err := c.transfer(a.Address); err != nil {
			b.Log.Warn("a player's transfer failed", "address", a.Address, "err", err)
		}
	}
	return struct{}{}
}
