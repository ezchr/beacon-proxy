package plugin_test

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/ezchr/beacon-proxy/plugin"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// A player of a version Beacon doesn't speak, the whole way: a game over NetherNet saying it is
// protocol 100, Beacon's front door, a plugin that takes other versions (a translator with nothing
// to translate: its "old" version is today's under another number), and a game server behind Beacon.

type oldProtocol struct{ minecraft.Protocol }

func (oldProtocol) ID() int32   { return 100 }
func (oldProtocol) Ver() string { return protocol.CurrentVersion }

// backNet brings a translated player back, naming the connection they came on.
type backNet struct {
	openNet
	from net.Addr
}

func (n backNet) DialContext(ctx context.Context, _ string) (net.Conn, error) {
	return n.b.OpenPlayer(ctx, plugin.PlayerLogin{Name: "Steve", From: n.from, Transfer: func(string) error { return nil }})
}

type listenNet struct {
	l net.Listener
}

// checked passes on only connections that carry what a translator needs.
type checked struct {
	*plugin.VersionListener
	log *slog.Logger
}

func (l checked) Accept() (net.Conn, error) {
	c, err := l.VersionListener.Accept()
	if err != nil {
		return nil, err
	}
	if v := c.(*plugin.VersionConn); v.Protocol != 100 || strings.HasPrefix(v.RemoteAddr().String(), ":") {
		l.log.Error("a handed-over player is missing its version, key or address", "protocol", v.Protocol, "address", v.RemoteAddr())
		_ = v.Close()
		return nil, net.ErrClosed
	}
	return c, nil
}

func (listenNet) DialContext(context.Context, string) (net.Conn, error) { return nil, net.ErrClosed }
func (listenNet) PingContext(context.Context, string) ([]byte, error)   { return nil, net.ErrClosed }
func (n listenNet) Listen(string) (minecraft.NetworkListener, error) {
	return n.l.(minecraft.NetworkListener), nil
}

func versionsPlugin(b *plugin.Beacon) error {
	taken, err := b.TakeOtherVersions()
	if err != nil {
		return err
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	minecraft.RegisterNetwork("beacon-versions-test", func(*slog.Logger) minecraft.Network { return listenNet{checked{taken, b.Log}} })
	// AuthenticationDisabled is for the test's made-up player. A real plugin leaves it on.
	l, err := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		AcceptedProtocols: []minecraft.Protocol{oldProtocol{minecraft.DefaultProtocol}}}.Listen("beacon-versions-test", "")
	if err != nil {
		return err
	}
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				c := nc.(*minecraft.Conn)
				defer c.Close()
				id := c.IdentityData()
				d := minecraft.Dialer{IdentityData: id, ClientData: c.ClientData(), KeepXBLIdentityData: true, ClientLogin: true, ErrorLog: quiet}
				ctx, cancel := context.WithTimeout(b.Context, 20*time.Second)
				defer cancel()
				back := "beacon-back-" + c.RemoteAddr().String()
				minecraft.RegisterNetwork(back, func(*slog.Logger) minecraft.Network { return backNet{openNet{b}, c.RemoteAddr()} })
				out, err := d.DialContext(ctx, back, "127.0.0.1:19132")
				if err != nil {
					b.Log.Error("into Beacon", "err", err)
					return
				}
				defer out.Close()
				if err := out.DoSpawnContext(ctx); err != nil {
					b.Log.Error("spawn in Beacon", "err", err)
					return
				}
				if err := c.StartGame(out.GameData()); err != nil {
					b.Log.Error("spawn the player", "err", err)
					return
				}
				go func() {
					defer c.Close()
					for {
						pk, err := out.ReadPacket()
						if err != nil {
							return
						}
						if err := c.WritePacket(pk); err != nil {
							return
						}
					}
				}()
				for {
					pk, err := c.ReadPacket()
					if err != nil {
						return
					}
					if err := out.WritePacket(pk); err != nil {
						return
					}
				}
			}()
		}
	}()
	return os.WriteFile("ready", nil, 0o644)
}

// gameNet is how the player's game reaches Beacon: NetherNet, with its login's key as the
// connection's.
type gameNet struct {
	url string
	// anonymous is a game too old to send an identity with its connection.
	anonymous bool
}

func (n gameNet) DialContextIdentity(ctx context.Context, _, _ string, key *ecdsa.PrivateKey) (net.Conn, error) {
	var id *nethernet.Identity
	if !n.anonymous {
		var err error
		if id, err = nethernet.ServerIdentity(key, "self"); err != nil {
			return nil, err
		}
	}
	return bridge.DialNetherNetBackend(ctx, n.url, id, slog.New(slog.NewTextHandler(io.Discard, nil)))
}
func (gameNet) DialContext(context.Context, string) (net.Conn, error) { return nil, net.ErrClosed }
func (gameNet) PingContext(context.Context, string) ([]byte, error)   { return nil, net.ErrClosed }
func (gameNet) Listen(string) (minecraft.NetworkListener, error)      { return nil, net.ErrClosed }

// portOf is the door's port number: NetherNet and RakNet share that UDP port in this test.
func portOf(t *testing.T, door string) int {
	_, port, err := net.SplitHostPort(door)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOtherVersions(t *testing.T) {
	t.Chdir(t.TempDir())
	log := slog.New(slog.NewTextHandler(writer(func(p []byte) { t.Log(strings.TrimSpace(string(p))) }), nil))
	addr := gameServer(t, "one")
	n := &bridge.Network{Servers: []bridge.ServerConfig{{Name: "one", Address: addr, Transport: "raknet"}},
		Default: "one", Try: []string{"one"}, Dir: t.TempDir(), Log: log, ForwardingSecret: []byte(strings.Repeat("s", 32))}
	if err := n.Init(); err != nil {
		t.Fatal(err)
	}
	n.FetchAllPacks()

	dir := filepath.Join(t.TempDir(), "versions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	self, _ := os.Executable()
	manifest := fmt.Sprintf("name = \"versions\"\nversion = \"1\"\napi-version = 3\ncommand = [%q]\npermissions = [\"sign-logins\"]\n", self)
	if err := os.WriteFile(filepath.Join(dir, plugins.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &plugins.Manager{Dir: filepath.Dir(dir), Host: host{n, log}, Log: log, StopTimeout: 3 * time.Second,
		Configs: map[string]plugins.Config{"versions": {Enabled: true}}}
	bridge.SetOtherVersions(m.OtherVersions)
	defer bridge.SetOtherVersions(func() bridge.OtherVersionTaker { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	defer func() { cancel(); m.Wait() }()
	if !until(func() bool { _, err := os.Stat(filepath.Join(dir, "ready")); return err == nil }) {
		t.Fatal("the plugin did not start")
	}
	if !bridge.OtherVersionsTaken() {
		t.Fatal("nobody takes other versions")
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	door := free.Addr().String()
	_ = free.Close()
	// A Friends-style door: the join check must run for the translated player too.
	var checked atomic.Bool
	joinCheck := func(xuid, _ string) bool { checked.Store(true); return xuid == testXUID }
	if err := bridge.StartDirectIP(ctx, bridge.DirectIPConfig{KeyFile: "door.key", ListenAddress: door,
		Protocol: protocol.CurrentProtocol, Version: protocol.CurrentVersion,
		Relay: bridge.Config{Network: n, Log: log, CheckNonce: joinCheck, NetherNetUDPPort: portOf(t, door)}, Log: log}); err != nil {
		t.Fatal(err)
	}
	url := "http://" + door
	// RakNet on the same port, which NetherNet is played over too.
	udpPort := portOf(t, door)
	rak := bridge.DirectIPConfig{ListenAddress: door, Protocol: protocol.CurrentProtocol, Version: protocol.CurrentVersion,
		Relay: bridge.Config{Network: n, Log: log, CheckNonce: joinCheck, NetherNetUDPPort: udpPort}, Log: log}
	if err := bridge.StartRakNet(ctx, rak); err != nil {
		t.Fatal(err)
	}

	join := func(name string, anonymous bool, version minecraft.Protocol, overRakNet ...bool) error {
		network := "beacon-game-test-" + name
		minecraft.RegisterNetwork(network, func(*slog.Logger) minecraft.Network { return gameNet{url, anonymous} })
		dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
		defer dcancel()
		d := minecraft.Dialer{IdentityData: login.IdentityData{DisplayName: "Steve", XUID: testXUID, Identity: "6e327061-636b-3300-8000-000000000001"},
			KeepXBLIdentityData: true, DisablePortFollowing: true, Protocol: version, ErrorLog: log}
		address := "127.0.0.1:19132"
		if len(overRakNet) > 0 {
			network, address = "raknet", door
		}
		c, err := d.DialContext(dctx, network, address)
		if err != nil {
			return fmt.Errorf("join: %w", err)
		}
		defer c.Close()
		if err := c.DoSpawnContext(dctx); err != nil {
			return fmt.Errorf("spawn: %w", err)
		}
		if err := c.WritePacket(&packet.Text{TextType: packet.TextTypeChat, SourceName: "Steve", Message: "hello " + name, XUID: testXUID}); err != nil {
			return err
		}
		_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
		for {
			pk, err := c.ReadPacket()
			if err != nil {
				return fmt.Errorf("waiting for the server's answer: %w", err)
			}
			if text, ok := pk.(*packet.Text); ok && text.Message == "server one heard hello "+name {
				return nil
			}
		}
	}
	old := oldProtocol{minecraft.DefaultProtocol}
	if err := join("identity", false, old); err != nil {
		t.Fatal(err)
	}
	if err := join("anonymous", true, old); err != nil {
		t.Fatal("without an identity:", err)
	}
	if err := join("current-anonymous", true, minecraft.DefaultProtocol); err == nil {
		t.Fatal("a current game without an identity was let in")
	}
	if err := join("raknet-old", false, old, true); err != nil {
		t.Fatal("an old game over RakNet:", err)
	}
	// A current game over RakNet is Beacon's own, and its login is checked as ever: a made-up one is refused.
	if err := join("raknet-current", false, minecraft.DefaultProtocol, true); err == nil || !strings.Contains(err.Error(), "verify") {
		t.Fatal("a current game with a made-up login over RakNet:", err)
	}
	if !checked.Load() {
		t.Error("the translated player skipped the door's join check")
	}
}
