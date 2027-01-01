// Package plugins runs Beacon's plugins: programs in the plugins folder that Beacon starts,
// keeps running and talks to over a local, authenticated connection (docs/plugins.md).
//
// Plugins run out of process: each is its own executable, so one built with another toolchain,
// in another language, or one that crashes, never takes Beacon or its players with it. Beacon
// restarts a plugin that exits (with a growing wait between tries) and stops every plugin when it
// stops.
package plugins

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// APIVersion is the plugin API version this Beacon speaks. A plugin's manifest names the version
// it was written for; Beacon starts it if that version is this one or an older one (API 1
// and 2 plugins keep working: each version only adds methods, notifications and, in 3, requests
// Beacon sends to a plugin that subscribed to them).
const APIVersion = 3

// ManifestFile is the file in a plugin's folder that describes it.
const ManifestFile = "plugin.toml"

// PermSignLogins is the permission to have Beacon sign logins for backends.
const PermSignLogins = "sign-logins"

// PermPlayers is the permission to report players (players.join, players.leave, players.switch,
// chat.check) and to get Beacon's actions on them (player.kick, player.message, player.move).
const PermPlayers = "players"

// PermCommands is the permission to run Beacon's commands for players (commands.list,
// commands.run, commands.complete).
const PermCommands = "commands"

// PermProxy is the permission for API 3's events and proxy.* requests: to see and act on every
// player, add commands and servers, and run console commands.
const PermProxy = "proxy"

// PermInspect is the permission to inspect players: their whole logins (login_check) and everything
// between them and their servers (inspect.open).
const PermInspect = "inspect"

// Permissions are the permissions a manifest can ask for; the owner takes one away with
// <permission> = false under [plugins.<name>].
var Permissions = []string{PermProxy, PermInspect, PermSignLogins, PermPlayers, PermCommands}

// Manifest is a plugin's plugin.toml.
type Manifest struct {
	Name        string `toml:"name"`
	Version     string `toml:"version"`
	APIVersion  int    `toml:"api-version"`
	Description string `toml:"description"`
	// Executable is the program to run, relative to the plugin's folder. On Windows ".exe" is
	// added when the file without it does not exist.
	Executable string   `toml:"executable"`
	Args       []string `toml:"args"`
	// Command is instead of Executable for a plugin that a program on this machine runs, found in
	// PATH: ["python3", "main.py"]. It runs in the plugin's folder.
	Command []string `toml:"command"`
	// Depends are the plugins that must be there and running before this one starts.
	Depends []string `toml:"depends"`
	// Permissions the plugin asks for: "proxy", "inspect", "sign-logins", "players", "commands".
	Permissions []string `toml:"permissions"`
}

// ReadManifest reads and checks the manifest in dir.
func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return m, err
	}
	if err := toml.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", ManifestFile, err)
	}
	switch {
	case m.Name == "":
		return m, fmt.Errorf("%s has no name", ManifestFile)
	case strings.ContainsAny(m.Name, `/\ .`):
		return m, fmt.Errorf("%s: name %q: use letters, digits, - and _", ManifestFile, m.Name)
	case m.Executable == "" && len(m.Command) == 0:
		return m, fmt.Errorf("%s has no executable (or command)", ManifestFile)
	case m.Executable != "" && len(m.Command) > 0:
		return m, fmt.Errorf("%s has both executable and command: use one", ManifestFile)
	case m.APIVersion == 0:
		return m, fmt.Errorf("%s has no api-version", ManifestFile)
	case m.APIVersion > APIVersion:
		return m, fmt.Errorf("plugin needs plugin API %d; this Beacon has %d: update Beacon", m.APIVersion, APIVersion)
	case m.APIVersion < 1:
		return m, fmt.Errorf("api-version %d is not supported", m.APIVersion)
	}
	return m, nil
}

// Config is a plugin's [plugins.<name>] table in beacon.toml.
type Config struct {
	// Enabled is false only when the table says enabled = false: a plugin in the folder runs.
	Enabled bool
	// Deny lists permissions the owner takes away (sign-logins = false).
	Deny []string
	// Settings are the table's other keys, handed to the plugin in hello's result.
	Settings map[string]any
}

// ParseConfig reads one [plugins.<name>] table.
func ParseConfig(t map[string]any) (Config, error) {
	c := Config{Enabled: true, Settings: map[string]any{}}
	for k, v := range t {
		switch k {
		case "enabled":
			b, ok := v.(bool)
			if !ok {
				return c, fmt.Errorf("%s: write true or false, without quotes", k)
			}
			c.Enabled = b
		case PermProxy, PermInspect, PermSignLogins, PermPlayers, PermCommands:
			b, ok := v.(bool)
			if !ok {
				return c, fmt.Errorf("%s: write true or false, without quotes", k)
			}
			if !b {
				c.Deny = append(c.Deny, k)
			}
		default:
			c.Settings[k] = v
		}
	}
	sort.Strings(c.Deny)
	return c, nil
}

// Backend is one of Beacon's servers, as plugins see it.
type Backend struct {
	Name string `json:"name"`
	// Address is the address Beacon dials: a NetherNet signaling URL (http://host:port) for
	// transport "nethernet", host:port otherwise.
	Address   string `json:"address"`
	Transport string `json:"transport"`
	// Forwarding is how logins to it are signed: "endstone" (Endstone's [proxies.endgate]) or
	// "beacon" (Beacon's claim, the forwarding package).
	Forwarding string `json:"forwarding"`
	// JavaNative is java-native = true in beacon.toml: the server speaks Java Edition itself.
	JavaNative bool `json:"java_native"`
	// JavaAddress (java-address in beacon.toml) is where Java players reach a java-native server
	// (host:port): a plugin moving a Java player there sends them a Java transfer to it.
	JavaAddress string `json:"java_address,omitempty"`
}

// Player is who a login is for.
type Player struct {
	XUID     string `json:"xuid"`
	Name     string `json:"name"`
	Identity string `json:"identity"` // UUID
	// Address is where the player connected from (ip or ip:port).
	Address string `json:"address"`
	// Proxied: the player came through a Java proxy (Velocity) that checks bans itself.
	Proxied bool `json:"proxied,omitempty"`
}

// SignRequest is login.sign's params.
type SignRequest struct {
	Backend string `json:"backend"`
	Player  Player `json:"player"`
	// IdentityPublicKey is the base64 DER public key the login's client data is signed with
	// (the plugin's own per-connection key; it never sends private keys and gets none).
	IdentityPublicKey string `json:"identity_public_key"`
	// Claims are the login token's claims (xid, xname, identity, cpk...), for "endstone": Beacon
	// signs them with its forwarding key, adding iat, exp and endgate:player_info.
	Claims map[string]json.RawMessage `json:"claims,omitempty"`
}

// SignResult is login.sign's result.
type SignResult struct {
	Forwarding string `json:"forwarding"`
	// Token (endstone) replaces the login's chain token.
	Token string `json:"token,omitempty"`
	// Field and Claim (beacon): put Claim in the client data under Field.
	Field string          `json:"field,omitempty"`
	Claim json.RawMessage `json:"claim,omitempty"`
}

// Pack is one resource pack of the network's union (packs.list).
type Pack struct {
	UUID    string `json:"uuid"`
	Version string `json:"version"`
	Server  string `json:"server"`
	// Path is a file Beacon has the pack in, when it has one on disk.
	Path string `json:"path,omitempty"`
}

// ErrUnsupported is returned by a Host for an optional method it does not provide.
var ErrUnsupported = errors.New("not provided by this Beacon")

// Host is what Beacon gives plugins.
type Host interface {
	Backends() []Backend
	Sign(plugin string, req SignRequest) (SignResult, error)
	Packs() ([]Pack, error)
	Version() string
}

// Manager finds, runs and supervises the plugins in Dir.
type Manager struct {
	Dir     string
	Configs map[string]Config // by plugin name
	Host    Host
	Log     *slog.Logger
	// StopTimeout is how long a plugin gets to exit after Beacon asks it to. Default 10s.
	StopTimeout time.Duration
	// ReloadCheck is how long a plugin restarted by Reload must stay up to count as started.
	// Default 5s.
	ReloadCheck time.Duration
	// MinBackoff and MaxBackoff bound the wait before a crashed plugin is started again.
	MinBackoff, MaxBackoff time.Duration

	mu       sync.Mutex
	ctx      context.Context
	plugins  map[string]*plugin
	reloadMu sync.Mutex
	wg       sync.WaitGroup

	// API 3 (events.go): who gets which event, and the plugins' commands.
	subsMu     sync.Mutex
	subs       []connSubs
	table      atomic.Pointer[subTable]
	cmdMu      sync.Mutex
	commands   []registered
	refreshing atomic.Bool

	// Players being inspected and the plugins that do (inspect.go).
	inspectSeq atomic.Uint32
	inspectMu  sync.Mutex
	inspected  map[*inspection]bool
	inspectors map[*inspectConn]bool

	versionSeq atomic.Uint64 // players handed over (versions.go)

	// routes are the plugins' control port routes (http.go).
	routesMu sync.Mutex
	routes   []route

	// Permission nodes (permissions.go): beacon.toml's groups, and what plugins set, by player
	// and plugin.
	permMu      sync.Mutex
	groups      map[string]Group
	playerPerms map[string]map[string]map[string]bool

	// owners are the players each plugin reported (players.join), by XUID: the plugin Beacon
	// asks to kick, message or move them.
	ownersMu sync.Mutex
	owners   map[string]string
}

// Start finds the plugins and starts each enabled one. It returns at once; the plugins run until
// ctx is done, then Stop waits for them.
func (m *Manager) Start(ctx context.Context) {
	if m.Log == nil {
		m.Log = slog.Default()
	}
	if m.StopTimeout <= 0 {
		m.StopTimeout = 10 * time.Second
	}
	if m.MinBackoff <= 0 {
		m.MinBackoff = time.Second
	}
	if m.MaxBackoff <= 0 {
		m.MaxBackoff = time.Minute
	}
	m.mu.Lock()
	m.ctx = ctx
	m.plugins = map[string]*plugin{}
	m.mu.Unlock()
	m.inspectMu.Lock()
	if m.inspected == nil {
		m.inspected, m.inspectors = map[*inspection]bool{}, map[*inspectConn]bool{}
	}
	m.inspectMu.Unlock()
	if names := m.scan(); len(names) > 0 {
		m.Log.Info("plugins: started", "plugins", names, "api", APIVersion)
	}
}

// scan starts the enabled plugins of the folder that are not running yet, and names them.
func (m *Manager) scan() (names []string) {
	m.mu.Lock()
	configs, ctx := m.Configs, m.ctx
	m.mu.Unlock()
	entries, err := os.ReadDir(m.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		m.Log.Warn("plugins: cannot read the plugins folder", "dir", m.Dir, "err", err)
		return
	}
	inFolder := map[string]string{}
	type found struct {
		man Manifest
		dir string
		cfg Config
	}
	var all []found
	enabled := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(m.Dir, e.Name())
		man, err := ReadManifest(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			m.Log.Error("plugins: not loaded", "folder", e.Name(), "err", err)
			continue
		}
		if other, dup := inFolder[man.Name]; dup {
			m.Log.Error("plugins: two plugins are called the same: the second is not loaded", "plugin", man.Name, "folder", e.Name(), "first", other)
			continue
		}
		inFolder[man.Name] = e.Name()
		cfg, ok := configs[man.Name]
		if !ok {
			cfg = Config{Enabled: true, Settings: map[string]any{}}
		}
		if !cfg.Enabled {
			m.Log.Info("plugins: disabled in beacon.toml", "plugin", man.Name)
			continue
		}
		all = append(all, found{man, dir, cfg})
		enabled[man.Name] = true
	}
	for _, f := range all {
		man, dir, cfg := f.man, f.dir, f.cfg
		if err := missing(man, enabled); err != nil {
			m.Log.Error("plugins: not loaded", "plugin", man.Name, "err", err)
			continue
		}
		m.mu.Lock()
		if _, dup := m.plugins[man.Name]; dup {
			m.mu.Unlock()
			continue
		}
		pctx, stop := context.WithCancel(ctx)
		p := &plugin{m: m, name: man.Name, dir: dir, stop: stop, done: make(chan struct{}), man: man, cfg: cfg, ctl: make(chan *swapReq)}
		m.plugins[man.Name] = p
		m.mu.Unlock()
		names = append(names, man.Name)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer close(p.done)
			defer stop()
			p.supervise(pctx)
		}()
	}
	sort.Strings(names)
	for _, c := range sortedKeys(configs) {
		if _, ok := inFolder[c]; !ok && configs[c].Enabled {
			if _, err := os.Stat(filepath.Join(m.Dir, c, ManifestFile)); err != nil {
				m.Log.Warn("plugins: beacon.toml configures a plugin that is not in the plugins folder", "plugin", c, "dir", m.Dir)
			}
		}
	}
	return names
}

// Wait waits until every plugin has stopped (after ctx given to Start is done).
func (m *Manager) Wait() {
	if m != nil {
		m.wg.Wait()
	}
}

// BackendsChanged tells every connected plugin the backend list changed (reload).
func (m *Manager) BackendsChanged() {
	if m == nil || m.Host == nil {
		return
	}
	list := m.Host.Backends()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.plugins {
		p.notify("backends.changed", map[string]any{"backends": list})
	}
}

// Names lists the plugins Beacon runs (running now or waiting to start again).
func (m *Manager) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sortedKeys(m.plugins)
}

// Running lists the plugins that are running now, by name.
func (m *Manager) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for name, p := range m.plugins {
		if p.isRunning() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func secretEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// listenLoopback opens the plugin's port: loopback only, any free port.
func listenLoopback() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
