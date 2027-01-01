package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/ezchr/beacon-proxy/forwarding"
	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/ezchr/beacon-proxy/internal/proxy"
)

// Plugins (docs/plugins.md): programs in the plugins folder next to beacon.toml, each run in its
// own process and talking to Beacon over a loopback connection. This file is what Beacon gives
// them: its server list, login signing with its forwarding keys, its log.

// pluginManager runs the plugins; nil before startPlugins.
var pluginManager *plugins.Manager

// pluginsConfig reads [plugins]: dir = "..." and one [plugins.<name>] table per plugin.
func (t tomlConfig) pluginsConfig() (string, map[string]plugins.Config, error) {
	dir := "plugins"
	out := map[string]plugins.Config{}
	for k, v := range t.Plugins {
		switch v := v.(type) {
		case map[string]any:
			c, err := plugins.ParseConfig(v)
			if err != nil {
				return "", nil, fmt.Errorf("[plugins.%s] %w", k, err)
			}
			out[k] = c
		case string:
			if k != "dir" {
				return "", nil, fmt.Errorf("[plugins] %s: plugin settings go in a [plugins.%s] table", k, k)
			}
			dir = v
		default:
			return "", nil, fmt.Errorf("[plugins] %s: plugin settings go in a [plugins.%s] table", k, k)
		}
	}
	return dir, out, nil
}

// startPlugins starts the plugins in cfg.PluginsDir. They stop when ctx is done; wait with
// pluginManager.Wait.
func startPlugins(ctx context.Context, cfg FileConfig, log *slog.Logger) {
	if relayless(cfg) {
		if m, _ := filepath.Glob(filepath.Join(cfg.PluginsDir, "*", plugins.ManifestFile)); len(m) > 0 {
			log.Warn(`plugins: not started: they need mode = "relay" (in relayless mode players connect to the server itself)`)
		}
		return
	}
	pluginManager = &plugins.Manager{
		Dir:     cfg.PluginsDir,
		Configs: cfg.Plugins,
		Host:    pluginHost{log: log},
		Log:     log,
	}
	pluginManager.SetGroups(cfg.Permissions)
	bridge.PluginPlayerActions = pluginManager
	bridge.SetHooks(pluginManager)
	bridge.SetOtherVersions(pluginManager.OtherVersions)
	pluginManager.Start(ctx)
}

// pluginHost is plugins.Host for this Beacon.
type pluginHost struct{ log *slog.Logger }

func (pluginHost) Version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				return s.Value[:7]
			}
		}
		if bi.Main.Version != "" {
			return bi.Main.Version
		}
	}
	return "dev"
}

// Backends is the running server list.
func (pluginHost) Backends() []plugins.Backend {
	runningMu.Lock()
	servers := running.Servers
	runningMu.Unlock()
	return pluginBackends(servers)
}

func pluginBackends(servers []bridge.ServerConfig) []plugins.Backend {
	out := make([]plugins.Backend, 0, len(servers))
	for _, s := range servers {
		b := plugins.Backend{Name: s.Name, Address: s.Address, Transport: s.Transport, Forwarding: "beacon", JavaNative: s.JavaNative,
			JavaAddress: s.JavaAddress}
		if b.Transport == "" {
			b.Transport = bridge.TransportNetherNet
			if a, err := bridge.NormalizeNetherNetAddress(s.Address); err == nil {
				b.Address = a
			}
		}
		if s.Forwarding == bridge.ForwardingEndstone {
			b.Forwarding = bridge.ForwardingEndstone
		}
		out = append(out, b)
	}
	return out
}

func (h pluginHost) backend(name string) (bridge.ServerConfig, bool) {
	runningMu.Lock()
	defer runningMu.Unlock()
	for _, s := range running.Servers {
		if strings.EqualFold(s.Name, name) {
			return s, true
		}
	}
	return bridge.ServerConfig{}, false
}

// Sign signs a login for a backend with the backend's forwarding.
func (h pluginHost) Sign(plugin string, req plugins.SignRequest) (plugins.SignResult, error) {
	s, ok := h.backend(req.Backend)
	if !ok {
		return plugins.SignResult{}, fmt.Errorf("no server %q in beacon.toml", req.Backend)
	}
	// The checks a Bedrock player gets at the relay: bans, closed network, allowed lists.
	xuid := req.Player.XUID
	if xuid == "" {
		_ = json.Unmarshal(req.Claims["xid"], &xuid)
	}
	n := pluginNetwork()
	if n == nil { // nothing can be checked yet
		return plugins.SignResult{}, &plugins.Refusal{Message: "The server is starting. Try again in a moment."}
	}
	login := n.PluginLogin
	if req.Player.Proxied {
		login = n.PluginLoginBehindProxy // the Java proxy checks bans (docs/plugins.md, player.open)
	}
	if msg, refused := login(xuid, req.Player.Name, req.Player.Address, s.Name, allowedXUIDs()); refused {
		h.log.Info("plugins: login refused", "plugin", plugin, "server", s.Name, "xuid", xuid, "name", req.Player.Name, "why", msg)
		return plugins.SignResult{}, &plugins.Refusal{Message: msg}
	}
	now := time.Now()
	if s.Forwarding == bridge.ForwardingEndstone {
		key, err := bridge.EndstoneKey(h.log)
		if err != nil {
			return plugins.SignResult{}, fmt.Errorf("endstone forwarding key: %w", err)
		}
		ip := hostOnly(req.Player.Address)
		if ip == "" {
			ip = "127.0.0.1"
		}
		token, err := proxy.SignEndstoneToken(key, req.Claims, ip, now)
		if err != nil {
			return plugins.SignResult{}, err
		}
		var xid string
		_ = json.Unmarshal(req.Claims["xid"], &xid)
		h.log.Info("plugins: login signed", "plugin", plugin, "server", s.Name, "forwarding", "endstone", "xuid", xid, "name", req.Player.Name)
		return plugins.SignResult{Forwarding: bridge.ForwardingEndstone, Token: token}, nil
	}
	runningMu.Lock()
	secret := running.ForwardingSecret
	runningMu.Unlock()
	if len(secret) == 0 {
		return plugins.SignResult{}, fmt.Errorf("server %s uses Beacon's forwarding, which needs mode = \"relay\" (no forwarding secret)", s.Name)
	}
	if req.IdentityPublicKey == "" || req.Player.XUID == "" {
		return plugins.SignResult{}, fmt.Errorf("beacon forwarding needs identity_public_key and player.xuid")
	}
	jti := make([]byte, 16)
	_, _ = rand.Read(jti)
	c := forwarding.Claim{Version: 1, XUID: req.Player.XUID, Name: req.Player.Name, Identity: req.Player.Identity,
		IP: req.Player.Address, Server: s.Name, IssuedAt: now.Unix(), ID: hex.EncodeToString(jti)}
	forwarding.Sign(&c, req.IdentityPublicKey, secret)
	b, err := json.Marshal(c)
	if err != nil {
		return plugins.SignResult{}, err
	}
	h.log.Info("plugins: login signed", "plugin", plugin, "server", s.Name, "forwarding", "beacon", "xuid", c.XUID, "name", c.Name)
	return plugins.SignResult{Forwarding: "beacon", Field: forwarding.Field, Claim: b}, nil
}

// Packs: the network's pack union is not offered to plugins yet (plugins download packs from
// the servers themselves).
func (pluginHost) Packs() ([]plugins.Pack, error) { return nil, plugins.ErrUnsupported }

func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return strings.Trim(addr, "[]")
}

// offlineMode is beacon -offline: no relay runs, so plugins get a network of their own
// (pluginNetwork) for their players' commands and moderation.
var offlineMode bool

var (
	offlineNetOnce sync.Once
	offlineNet     *bridge.Network
)

// pluginNetwork is the network plugin players join: the relay's, or with -offline one made from
// beacon.toml for the plugins alone. nil while Beacon is starting, or with no servers.
func pluginNetwork() *bridge.Network {
	if n := network; n != nil {
		return n
	}
	if !offlineMode {
		return nil
	}
	offlineNetOnce.Do(func() {
		runningMu.Lock()
		cfg := running
		runningMu.Unlock()
		servers, err := normalizeServers(cfg.Servers)
		if err != nil || len(servers) == 0 {
			return
		}
		dir := cfg.NetworkDir
		if dir == "" {
			dir = "network"
		}
		_ = os.MkdirAll(dir, 0o755) // Init makes it in a normal run: moderation.json goes there
		n := &bridge.Network{Servers: servers, Default: cfg.DefaultServer, Try: cfg.Try, Dir: dir,
			Admins: adminSet(cfg.Admins), Log: slog.Default(), ForwardingSecret: cfg.ForwardingSecret,
			Identity: identityCacheFor(nil, slog.Default()).Identity}
		// Players a plugin brings in go through the relay's code: the network
		// must be a working one, with the servers' content and packs (servers it reaches without an
		// Xbox account only: RakNet, TCP, or Endstone forwarding).
		if n.Default == "" {
			n.Default = servers[0].Name
		}
		if err := n.Init(); err != nil {
			slog.Default().Error("offline network for the plugins", "err", err)
			return
		}
		n.FetchAllPacks()
		offlineNet = n
	})
	return offlineNet
}

// allowedXUIDs is allowed-xuids in beacon.toml as a check; nil when everyone may join.
func allowedXUIDs() func(string) bool {
	runningMu.Lock()
	list := running.AllowedXUIDs
	runningMu.Unlock()
	if len(list) == 0 {
		return nil
	}
	set := make(map[string]bool, len(list))
	for _, x := range list {
		set[x] = true
	}
	return func(x string) bool { return set[x] }
}

var errNoNetwork = errors.New("Beacon has no server network yet")

// PlayerJoin notes a plugin's player, unless Beacon refuses them.
func (h pluginHost) PlayerJoin(plugin string, p plugins.JavaPlayer) error {
	n := pluginNetwork()
	if n == nil {
		return errNoNetwork
	}
	if _, ok := h.backend(p.Server); !ok {
		return fmt.Errorf("no server %q in beacon.toml", p.Server)
	}
	login := n.PluginLogin
	if p.Proxied {
		login = n.PluginLoginBehindProxy
	}
	if msg, refused := login(p.XUID, p.Name, p.Address, p.Server, allowedXUIDs()); refused {
		h.log.Info("plugins: player refused", "plugin", plugin, "xuid", p.XUID, "name", p.Name, "why", msg)
		return &plugins.Refusal{Message: msg}
	}
	n.PluginPlayerJoin(bridge.PluginPlayer{XUID: p.XUID, Name: p.Name, UUID: p.UUID, Server: p.Server, Address: p.Address, Plugin: plugin})
	h.log.Info("plugins: player joined", "plugin", plugin, "xuid", p.XUID, "name", p.Name, "server", p.Server)
	return nil
}

// PlayerLeave forgets a plugin's player.
func (h pluginHost) PlayerLeave(plugin, xuid string) {
	if n := pluginNetwork(); n != nil {
		n.PluginPlayerLeave(xuid)
	}
	h.log.Info("plugins: player left", "plugin", plugin, "xuid", xuid)
}

// PlayerSwitch notes a plugin's player on another server.
func (h pluginHost) PlayerSwitch(plugin, xuid, server string) error {
	s, ok := h.backend(server)
	if !ok {
		return fmt.Errorf("no server %q in beacon.toml", server)
	}
	if n := pluginNetwork(); n == nil || !n.PluginPlayerSwitch(xuid, s.Name) {
		return fmt.Errorf("no player %s", xuid)
	}
	h.log.Info("plugins: player switched", "plugin", plugin, "xuid", xuid, "server", s.Name)
	return nil
}

// ChatCheck checks a chat line of a plugin's player. Cross-server chat needs nothing more: the
// player is on their server as any player is, and that server shares its chat.
func (h pluginHost) ChatCheck(plugin, xuid, message string) (plugins.ChatResult, error) {
	n := pluginNetwork()
	if n == nil {
		return plugins.ChatResult{Allow: true}, nil
	}
	allow, lines, err := n.PluginChat(xuid, message)
	return plugins.ChatResult{Allow: allow, Lines: lines}, err
}

// Commands are Beacon's commands the player of xuid may use.
func (h pluginHost) Commands(xuid string) []plugins.Command {
	n := pluginNetwork()
	if n == nil {
		return nil
	}
	var out []plugins.Command
	for _, c := range n.PluginCommands(xuid) {
		out = append(out, plugins.Command{Name: c.Name, Description: c.Description, Usage: c.Usage, Check: c.Check})
	}
	return out
}

// RunCommand runs a command line of a plugin's player as them.
func (h pluginHost) RunCommand(plugin, xuid, line string) (plugins.CommandResult, error) {
	n := pluginNetwork()
	if n == nil {
		return plugins.CommandResult{}, errNoNetwork
	}
	handled, lines, err := n.RunPluginCommand(xuid, line)
	if err != nil {
		return plugins.CommandResult{}, err
	}
	if handled {
		h.log.Info("plugins: command run", "plugin", plugin, "xuid", xuid, "command", line)
	}
	return plugins.CommandResult{Handled: handled, Lines: lines}, nil
}

// Complete suggests the last argument of one of Beacon's commands.
func (h pluginHost) Complete(xuid, line string) []string {
	if n := pluginNetwork(); n != nil {
		return n.PluginComplete(xuid, line)
	}
	return nil
}
