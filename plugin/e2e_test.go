package plugin_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/ezchr/beacon-proxy/plugin"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// The whole way: this test binary is started by Beacon's plugin manager as a plugin written with
// this package. The plugin brings its own players in (OpenPlayer), Beacon's relay puts them on two
// real game servers, and the plugin's events and requests act on them.

const testXUID = "2535000000000001"

func TestMain(m *testing.M) {
	if os.Getenv("BEACON_PLUGIN_ADDR") != "" {
		if wd, err := os.Getwd(); err == nil && filepath.Base(wd) == "versions" {
			plugin.Main(versionsPlugin)
			return
		}
		if os.Getenv("PLUGIN_BENCH") != "" {
			plugin.Main(benchPlugin)
			return
		}
		plugin.Main(testPlugin)
		return
	}
	os.Exit(m.Run())
}

type openNet struct{ b *plugin.Beacon }

func (n openNet) DialContext(ctx context.Context, address string) (net.Conn, error) {
	return n.b.OpenPlayer(ctx, plugin.PlayerLogin{Name: "Steve", Address: "203.0.113.7:4000",
		Transfer: func(string) error { return nil }})
}
func (openNet) PingContext(context.Context, string) ([]byte, error) { return nil, net.ErrClosed }
func (openNet) Listen(string) (minecraft.NetworkListener, error)    { return nil, net.ErrClosed }

// client is the player's game.
type client struct {
	c   *minecraft.Conn
	mu  sync.Mutex
	got []string
	cmd *packet.AvailableCommands
}

func dial(b *plugin.Beacon, name, xuid string) (*client, error) {
	ctx, cancel := context.WithTimeout(b.Context, 20*time.Second)
	defer cancel()
	d := minecraft.Dialer{IdentityData: login.IdentityData{DisplayName: name, XUID: xuid, Identity: "6e327061-636b-3300-8000-0000000000" + xuid[len(xuid)-2:]},
		ClientData: login.ClientData{DeviceModel: "Test PC", DeviceOS: protocol.DeviceWin10,
			SkinImageWidth: 64, SkinImageHeight: 64, SkinData: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{90, 60, 30, 255}, 64*64))}, KeepXBLIdentityData: true, ErrorLog: slog.New(slog.NewTextHandler(io.Discard, nil))}
	d.ClientLogin = true
	c, err := d.DialContext(ctx, "beacon-plugin-test", "127.0.0.1:19132")
	if err != nil {
		return nil, err
	}
	if err := c.DoSpawnContext(ctx); err != nil {
		return nil, err
	}
	x := &client{c: c}
	go func() {
		for {
			pk, err := c.ReadPacket()
			if err != nil {
				x.add("closed " + err.Error())
				return
			}
			switch pk := pk.(type) {
			case *packet.Text:
				x.add("text " + pk.Message)
			case *packet.SetTitle:
				x.add(fmt.Sprintf("title %d %s", pk.ActionType, pk.Text))
			case *packet.SetPlayerGameType:
				x.add(fmt.Sprintf("game mode %d", pk.GameType))
			case *packet.ToastRequest:
				x.add("toast " + pk.Title)
			case *packet.AvailableCommands:
				x.mu.Lock()
				x.cmd = pk
				x.mu.Unlock()
			case *packet.ScriptMessage:
				x.add("script " + pk.Identifier)
			case *packet.NetworkStackLatency:
				_ = c.WritePacket(&packet.NetworkStackLatency{Timestamp: pk.Timestamp * 1_000_000}) // as the game does
			case *packet.ChangeDimension:
				_ = c.WritePacket(&packet.PlayerAction{EntityRuntimeID: c.GameData().EntityRuntimeID, ActionType: protocol.PlayerActionDimensionChangeDone})
			case *packet.ModalFormRequest:
				x.add("form " + string(pk.FormData))
				_ = c.WritePacket(&packet.ModalFormResponse{FormID: pk.FormID, ResponseData: protocol.Option([]byte("1"))})
			}
		}
	}()
	return x, nil
}

func (x *client) add(s string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.got = append(x.got, s)
}

func (x *client) saw(s string) bool {
	return until(func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		return slices.ContainsFunc(x.got, func(g string) bool { return strings.Contains(g, s) })
	})
}

// sawNow is saw without waiting: for what must not have come.
func (x *client) sawNow(s string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.ContainsFunc(x.got, func(g string) bool { return strings.Contains(g, s) })
}

func (x *client) say(line string) {
	_ = x.c.WritePacket(&packet.Text{TextType: packet.TextTypeChat, SourceName: "Steve", Message: line, XUID: testXUID})
}

func (x *client) command(line string) {
	_ = x.c.WritePacket(&packet.CommandRequest{CommandLine: line})
}

func until(f func() bool) bool {
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return true
		}
	}
	return f()
}

// testPlugin is the plugin; it writes "ok <what>" or "FAIL <what>" lines to its folder's out.txt.
func testPlugin(b *plugin.Beacon) error {
	minecraft.RegisterNetwork("beacon-plugin-test", func(*slog.Logger) minecraft.Network { return openNet{b} })
	out, err := os.Create("out.txt")
	if err != nil {
		return err
	}
	check := func(what string, ok bool, more ...any) {
		if ok {
			fmt.Fprintln(out, "ok", what)
		} else {
			fmt.Fprintln(out, append([]any{"FAIL", what}, more...)...)
		}
	}
	var mu sync.Mutex
	var events []string
	note := func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, fmt.Sprintf(f, a...))
	}
	noted := func(s string) bool {
		return until(func() bool { mu.Lock(); defer mu.Unlock(); return slices.Contains(events, s) })
	}
	all := func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(events, " | ") }

	b.OnMessage("beacon:test", func(e *plugin.MessageEvent) { note("message %s %s %s", e.Player.Name, e.Player.Server, e.Data) })
	b.Serve("double", func(r *plugin.Request) (any, error) {
		var n int
		if err := r.Params(&n); err != nil {
			return nil, err
		}
		if n == 13 {
			panic("unlucky")
		}
		return n * 2, nil
	})
	b.OnLogin(func(e *plugin.LoginEvent) {
		_ = e.Player.SetPermission("vip.*", true)
		note("login %s %s %s %s", e.Player.Name, e.Player.Edition, e.Player.Address, e.Player.Plugin)
		if e.Player.Name == "Banned" {
			e.Deny("not you")
		}
	})
	b.OnLoginCheck(func(e *plugin.LoginCheckEvent) {
		note("check %s %s login %v client data %v", e.Player.Name, e.ClientData.DeviceModel, len(e.Login) > 0, e.ClientData.SkinData != "")
		if e.Player.Name == "Cheat" {
			e.Deny("no cheats")
		}
	})
	b.OnReload(func() { note("reload") })
	// The first inspector plays an anticheat; the second only starts once the player is playing.
	inspect := func(name string) plugin.Inspect {
		marks := map[int64]bool{}
		return plugin.Inspect{FromClient: []uint32{packet.IDText}, FromServer: []uint32{packet.IDText, packet.IDSetPlayerGameType},
			Start: func(p *plugin.InspectedPlayer) *plugin.Inspector {
				note("%s: start %s on %s resumed %v start game %v state %d", name, p.Player.Name, p.Server, p.Resumed, len(p.StartGame) > 0, len(p.State))
				return &plugin.Inspector{
					Client: func(id uint32, payload []byte) bool {
						if bytes.Contains(payload, []byte("dropme")) {
							note("%s: dropped", name)
							return false
						}
						return true
					},
					Batch: func(b plugin.Batch) {
						marks[b.Mark] = true
						for _, pk := range b.Packets {
							if bytes.Contains(pk, []byte("heard mark me")) {
								note("%s: saw the server's text on %s", name, b.Server)
							}
						}
					},
					Answered: func(a int64) {
						if marks[a/1_000_000] {
							note("%s: answered", name)
						} else {
							note("%s: answered a mark it never saw", name)
						}
					},
					Server: func(server string, sg []byte) { note("%s: moved to %s %v", name, server, len(sg) > 0) },
					Close:  func() { note("%s: closed", name) },
				}
			}}
	}
	if _, err := b.Inspect(inspect("first")); err != nil {
		return err
	}
	if err := b.Handle("e2e", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusTeapot)
		fmt.Fprintf(w, "%s %s %s %s", r.Method, r.URL.Path, r.URL.Query().Get("a"), body)
	})); err != nil {
		return err
	}
	b.OnChooseServer(func(e *plugin.ChooseServerEvent) {
		note("choose %v", e.Servers)
		e.Server = "two"
	})
	b.OnJoin(func(p *plugin.Player) { note("join %s on %s", p.Name, p.Server) })
	b.OnLeave(func(p *plugin.Player) { note("leave %s", p.Name) })
	b.OnSwitch(func(p *plugin.Player, from string) { note("switch %s %s to %s", p.Name, from, p.Server) })
	b.OnBeforeSwitch(func(e *plugin.BeforeSwitchEvent) {
		if e.Server == "closed" {
			e.Deny("closed today")
		}
	})
	b.OnKicked(func(e *plugin.KickedEvent) {
		note("kicked from %s: %s", e.Server, e.Reason)
		e.Disconnect = "bye now"
	})
	b.OnChat(func(e *plugin.ChatEvent) {
		if e.Message == "secret" {
			e.Cancelled = true
			return
		}
		e.Message = strings.ReplaceAll(e.Message, "darn", "****")
	})
	b.OnCommand(func(e *plugin.CommandEvent) {
		if e.Line == "/old" {
			e.Line = "/hello there"
		}
	})
	b.OnPackets(plugin.FromServer, []uint32{packet.IDSetTime}, func(e *plugin.PacketEvent) { note("time %d", len(e.Payload)); e.Drop() })
	b.WatchPackets(plugin.FromClient, []uint32{packet.IDText}, func(e *plugin.PacketEvent) { note("watched text") })
	b.OnServerList(func(e *plugin.ServerListEvent) { e.Name = "changed" })
	if err := b.Command(plugin.Command{Name: "hello", Description: "Say hello", Aliases: []string{"hi"},
		Params: []plugin.Param{{Name: "who", Type: "enum", Options: []string{"you", "there"}}},
		Run:    func(c *plugin.Call) { c.Replyf("hello %s from %s", c.Arg(0), c.Label) }}); err != nil {
		return err
	}
	if err := b.Command(plugin.Command{Name: "boss", Role: plugin.Admin, Run: func(c *plugin.Call) { c.Reply("yes boss") }}); err != nil {
		return err
	}
	if err := b.Command(plugin.Command{Name: "server", Run: func(c *plugin.Call) { c.Reply("my server") }}); err != nil {
		return err
	}
	if err := b.Command(plugin.Command{Name: "lounge", Permission: "vip.lounge", Run: func(c *plugin.Call) { c.Reply("the lounge") }}); err != nil {
		return err
	}
	if err := b.Command(plugin.Command{Name: "ping", Role: plugin.Admin, Run: func(c *plugin.Call) { c.Reply("my ping") }}); err != nil {
		return err
	}

	go func() {
		defer fmt.Fprintln(out, "done")
		var s struct{ Listen string }
		check("config", b.Config(&s) == nil && s.Listen == "x")
		if _, err := dial(b, "Banned", "2535000000000009"); err == nil {
			check("login denied", false)
		} else {
			check("login denied", strings.Contains(err.Error(), "not you"), err)
		}
		if _, err := dial(b, "Cheat", "2535000000000008"); err == nil {
			check("login check denied", false)
		} else {
			check("login check denied", strings.Contains(err.Error(), "no cheats"), err)
		}
		x, err := dial(b, "Steve", testXUID)
		if err != nil {
			check("join", false, err)
			return
		}
		check("join on the chosen server", noted("join Steve on two"), all())
		check("login event", noted("login Steve java 203.0.113.7:4000 e2e"), all())
		p, err := b.Player("steve")
		if err != nil {
			check("find player", false, err)
			return
		}
		check("player", p.Edition == "java" && p.Server == "two" && p.Plugin == "e2e" && p.Version != "" && p.XUID == testXUID, fmt.Sprintf("%+v", p))
		check("message", p.Message("one", "two") == nil && x.saw("text one") && x.saw("text two"))
		check("title", p.ShowTitle(plugin.Title{Title: "big", ActionBar: "bar"}) == nil && x.saw("title 2 big") && x.saw("title 4 bar"))
		check("toast", p.Toast("tt", "m") == nil && x.saw("toast tt"))
		n, err := p.ShowMenu(plugin.Menu{Title: "m", Buttons: []plugin.Button{{Text: "a"}, {Text: "b"}}})
		check("menu", err == nil && n == 1, n, err)
		x.command("/hi you")
		check("command by alias", x.saw("text hello you from hi"))
		x.command("/old")
		check("command changed", x.saw("text hello there from hello"))
		x.command("/boss")
		check("admin command goes to the server", x.saw("server two got /boss"))
		x.command("/server")
		check("Beacon's command replaced", x.saw("text my server"))
		x.command("/ping")
		check("replaced for admins only", x.saw("server two got /ping"))
		x.mu.Lock()
		names := ""
		if x.cmd != nil {
			for _, c := range x.cmd.Commands {
				names += c.Name + " "
			}
		}
		x.mu.Unlock()
		check("command list", strings.Contains(names, "hello ") && strings.Contains(names, "fromserver ") && !strings.Contains(names, "boss ") &&
			strings.Count(names, " server ") == 1 && !strings.Contains(names, "ping "), names)
		_ = b.RemoveCommand("server")
		x.command("/server")
		check("Beacon's command is back", x.saw("You are on"))
		x.say("secret")
		x.say("darn it")
		check("chat changed", x.saw("server two heard **** it"))
		check("chat cancelled", !slices.ContainsFunc(x.got, func(g string) bool { return strings.Contains(g, "secret") }))
		check("watched", noted("watched text"))
		check("packet event", noted("time 1"), all())
		check("login check", noted("check Steve Test PC login true client data true"), all())
		check("inspection starts", noted("first: start Steve on two resumed false start game true state 0"), all())
		check("permissions", p.HasPermission("vip.lounge") && !p.HasPermission("other") && p.HasPermission("group.a") && !p.HasPermission("group.b"))
		x.command("/lounge")
		check("command with a permission", x.saw("text the lounge"))
		_ = p.SetPermission("vip.lounge", false)
		check("permission taken away", !p.HasPermission("vip.lounge") && p.HasPermission("vip.other"))
		x.command("/lounge")
		check("command without its permission", x.saw("server two got /lounge"))
		_ = p.UnsetPermission("vip.lounge")
		check("permission back", p.HasPermission("vip.lounge"))
		check("message to a server", p.SendMessage("beacon:test", []byte("hi")) == nil && b.SendToServer("TWO", "beacon:test", []byte("all")) == nil)
		check("message from a server", noted("message Steve two re: hi") && noted("message Steve two re: all"), all())
		check("message to nobody", b.SendToServer("one", "beacon:test", nil) != nil && p.SendMessage("other:test", nil) != nil)
		_ = x.c.WritePacket(&packet.ScriptMessage{Identifier: "beacon:test", Data: []byte("fake")})
		_ = x.c.WritePacket(&packet.ScriptMessage{Identifier: "game:test", Data: []byte("real")})
		check("the game can't fake a message", x.saw("script game:test") && !strings.Contains(all(), "fake") && !x.sawNow("script beacon:test"), all())
		var twice int
		check("call", b.Call(b.Context, "e2e", "double", 21, &twice) == nil && twice == 42, twice)
		check("failed calls", b.Call(b.Context, "e2e", "double", 13, nil) != nil && b.Call(b.Context, "e2e", "nope", 1, nil) != nil && b.Call(b.Context, "nobody", "x", 1, nil) != nil)
		info, err := b.Plugins()
		check("plugins", err == nil && len(info) == 1 && info[0].Name == "e2e" && info[0].Running, info, err)
		var ticks atomic.Int32
		stopTicks := b.Every(20*time.Millisecond, func() { ticks.Add(1) })
		b.After(10*time.Millisecond, func() { ticks.Add(100) })
		b.After(10*time.Millisecond, func() { ticks.Add(1000) })()
		check("timers", until(func() bool { return ticks.Load() >= 102 }))
		stopTicks()
		time.Sleep(30 * time.Millisecond)
		was0 := ticks.Load()
		time.Sleep(80 * time.Millisecond)
		check("stopped timers", ticks.Load() == was0 && was0 < 1000, was0)
		x.say("dropme")
		x.say("mark me")
		check("inspected batch", noted("first: saw the server's text on two"), all())
		check("inspected packet dropped", noted("first: dropped") && !x.sawNow("dropme"), all())
		check("mark answered", noted("first: answered") && !strings.Contains(all(), "never saw"), all())
		check("the server never gets the answer", !x.sawNow("got a latency answer"))
		check("game mode sent", x.saw("game mode 1"))
		late, err := b.Inspect(inspect("late"))
		check("late inspection", err == nil && noted("late: start Steve on two resumed true start game true state 1"), err, all())
		check("watch only", late != nil && late.SetWatchOnly(true) == nil)
		check("ban", b.Ban("2535000000000007", "Bad", "cheating", time.Hour) == nil)
		if _, err := dial(b, "Bad", "2535000000000007"); err == nil || !strings.Contains(err.Error(), "cheating") {
			check("banned player refused", false, err)
		}
		was, err := b.Unban("2535000000000007")
		check("unban", was && err == nil, err)
		err = p.Connect("closed")
		check("switch denied", err != nil && p.Refresh() == nil && p.Server == "two", err)
		err = p.Connect("one")
		check("switch", err == nil && noted("switch Steve two to one"), err, all())
		check("inspection follows", noted("first: moved to one true") && noted("late: moved to one true"), all())
		x.say("darn")
		check("chat on the new server", x.saw("server one heard ****"))
		check("switch to nowhere", p.Connect("nope") != nil)
		list, err := b.Servers()
		check("servers", err == nil && len(list) == 3 && list[0].Name == "one" && list[0].Players == 1, list, err)
		up, err := b.ServerUp("two")
		check("server up", up && err == nil, err)
		players, err := b.Players()
		check("players", err == nil && len(players) == 1, err)
		x.say("kick me")
		check("kicked event", noted("kicked from one: get out"), all())
		check("disconnected with the plugin's message", x.saw("bye now"), strings.Join(x.got, " | "))
		check("leave", noted("leave Steve"), all())
		check("inspection ends", noted("first: closed") && noted("late: closed"), all())
		check("reload event", noted("reload"), all())
		_, err = b.Player("Steve")
		check("gone", err != nil)
	}()
	return nil
}

// gameServer is a Bedrock server on RakNet that says what it hears.
func gameServer(t *testing.T, name string) string {
	t.Helper()
	l, err := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: slog.New(slog.NewTextHandler(io.Discard, nil))}.Listen("raknet", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				c := nc.(*minecraft.Conn)
				defer c.Close()
				if err := c.StartGame(minecraft.GameData{WorldName: name, EntityRuntimeID: 1, EntityUniqueID: 1, ChunkRadius: 4,
					PlayerPosition: [3]float32{0, 70, 0}, BaseGameVersion: protocol.CurrentVersion}); err != nil {
					return
				}
				say := func(m string) { _ = c.WritePacket(&packet.Text{TextType: packet.TextTypeRaw, Message: m}) }
				_ = c.WritePacket(&packet.SetTime{Time: 5})
				time.AfterFunc(150*time.Millisecond, func() { _ = c.WritePacket(&packet.SetPlayerGameType{GameType: 1}) })
				_ = c.WritePacket(&packet.AvailableCommands{Commands: []protocol.Command{{Name: "fromserver", AliasesOffset: 0xffffffff, Overloads: []protocol.CommandOverload{{}}}}})
				for {
					pk, err := c.ReadPacket()
					if err != nil {
						return
					}
					switch pk := pk.(type) {
					case *packet.Text:
						if pk.Message == "kick me" {
							_ = l.Disconnect(c, "get out")
							return
						}
						say("server " + name + " heard " + pk.Message)
					case *packet.NetworkStackLatency:
						say("got a latency answer")
					case *packet.ScriptMessage:
						_ = c.WritePacket(&packet.ScriptMessage{Identifier: pk.Identifier, Data: append([]byte("re: "), pk.Data...)})
					case *packet.CommandRequest:
						say("server " + name + " got " + pk.CommandLine)
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

// host is the program around the plugin manager.
type host struct {
	n   *bridge.Network
	log *slog.Logger
}

func (h host) Backends() (out []plugins.Backend) {
	for _, s := range h.n.Servers {
		out = append(out, plugins.Backend{Name: s.Name, Address: s.Address, Transport: s.Transport})
	}
	return out
}
func (host) Sign(string, plugins.SignRequest) (plugins.SignResult, error) {
	return plugins.SignResult{}, plugins.ErrUnsupported
}
func (host) Packs() ([]plugins.Pack, error)            { return nil, plugins.ErrUnsupported }
func (host) Version() string                           { return "test" }
func (h host) Network() *bridge.Network                { return h.n }
func (host) AddServer(string, plugins.ServerDef) error { return plugins.ErrUnsupported }
func (host) RemoveServer(string, string) error         { return plugins.ErrUnsupported }
func (host) Console(string) []string                   { return nil }
func (h host) ServePlayer(c bridge.LocalConn) {
	bridge.HandleLocal(context.Background(), c, bridge.Config{Network: h.n, Log: h.log})
}

func TestPluginEndToEnd(t *testing.T) {
	t.Chdir(t.TempDir()) // Beacon writes its logs where it runs
	var logs strings.Builder
	var logMu sync.Mutex
	log := slog.New(slog.NewTextHandler(writer(func(p []byte) { logMu.Lock(); defer logMu.Unlock(); logs.Write(p) }), nil))
	raknet := func(name, addr string) bridge.ServerConfig {
		return bridge.ServerConfig{Name: name, Address: addr, Transport: "raknet"}
	}
	one, two := gameServer(t, "one"), gameServer(t, "two")
	n := &bridge.Network{Servers: []bridge.ServerConfig{raknet("one", one), raknet("two", two), raknet("closed", two)},
		Default: "one", Try: []string{"one", "two"}, Dir: t.TempDir(), Log: log, ForwardingSecret: []byte(strings.Repeat("s", 32))}
	if err := n.Init(); err != nil {
		t.Fatal(err)
	}
	n.FetchAllPacks()

	dir := filepath.Join(t.TempDir(), "e2e")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	self, _ := os.Executable()
	manifest := fmt.Sprintf("name = \"e2e\"\nversion = \"1\"\napi-version = 3\ncommand = [%q]\npermissions = [\"proxy\", \"inspect\", \"sign-logins\"]\n", self)
	if err := os.WriteFile(filepath.Join(dir, plugins.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &plugins.Manager{Dir: filepath.Dir(dir), Host: host{n, log}, Log: log, StopTimeout: 3 * time.Second,
		Configs: map[string]plugins.Config{"e2e": {Enabled: true, Settings: map[string]any{"listen": "x"}}}}
	m.SetGroups(map[string]plugins.Group{"everyone": {Allow: []string{"group.*"}}, "staff": {Players: []string{testXUID}, Deny: []string{"group.b"}}})
	bridge.PluginPlayerActions = m
	bridge.SetHooks(m)
	defer bridge.SetHooks(nil)
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	defer func() { cancel(); m.Wait() }()

	file := filepath.Join(dir, "out.txt")
	time.AfterFunc(3*time.Second, m.Reloading)
	var got string
	for end := time.Now().Add(50 * time.Second); time.Now().Before(end) && !strings.Contains(got, "\ndone"); time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(file)
		got = string(b)
	}
	if e := m.ServerList(bridge.ListEntry{Name: "x", Players: 3}); e.Name != "changed" || e.Players != 3 {
		t.Errorf("server list %+v", e)
	}
	w := httptest.NewRecorder()
	if !m.ServeRoute(w, httptest.NewRequest("POST", "/e2e/x?a=b", strings.NewReader("hey"))) || w.Code != http.StatusTeapot || w.Body.String() != "POST /e2e/x b hey" {
		t.Errorf("route: %d %s", w.Code, w.Body)
	}
	if m.ServeRoute(httptest.NewRecorder(), httptest.NewRequest("GET", "/other", nil)) {
		t.Error("a path that is no plugin's was answered")
	}
	t.Log("\n" + got)
	if strings.Contains(got, "FAIL") || !strings.Contains(got, "\ndone") {
		logMu.Lock()
		defer logMu.Unlock()
		t.Fatalf("Beacon's log:\n%s", logs.String())
	}
}

type writer func([]byte)

func (w writer) Write(p []byte) (int, error) { w(p); return len(p), nil }
