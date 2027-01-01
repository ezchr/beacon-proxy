package main

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"text/template"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/pelletier/go-toml/v2"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// beacon.toml is the config file, laid out like Velocity's velocity.toml. It is read into a
// FileConfig (config.go), which the rest of the program uses as before. A config.json from before
// the rename is converted to beacon.toml on first start and renamed config.json.migrated.

const (
	tomlConfigFile    = "beacon.toml"
	legacyConfigFile  = "config.json"
	tomlConfigVersion = "1.0"

	modeRelay     = "relay"
	modeRelayless = "relayless"
)

// configCreated is set when loadBeaconConfig wrote a new default beacon.toml.
var configCreated bool

//go:embed default-beacon.toml
var defaultTOMLTemplate string

// tomlConfig mirrors beacon.toml.
type tomlConfig struct {
	ConfigVersion string `toml:"config-version"`
	Mode          string `toml:"mode"`
	Bind          string `toml:"bind"`
	// TrustSkins shows everyone's custom skin to players who only allow trusted skins (on unless false).
	TrustSkins           *bool               `toml:"trust-skins"`
	PingPassthrough      string              `toml:"ping-passthrough"`
	ForcedHosts          map[string][]string `toml:"forced-hosts"`
	Domain               string              `toml:"domain"`
	TLSCert              string              `toml:"tls-cert"`
	TLSKey               string              `toml:"tls-key"`
	MOTD                 string              `toml:"motd"`
	ShowMaxPlayers       int                 `toml:"show-max-players"`
	MaxPlayers           int                 `toml:"max-players"`
	ForwardingSecretFile string              `toml:"forwarding-secret-file"`

	// Servers holds "name = address" pairs, "name = { address = ..., transport = ... }" tables and
	// the "try" list, like Velocity's [servers].
	Servers map[string]any `toml:"servers"`

	// Plugins is [plugins]: dir, and a [plugins.<name>] table per plugin (plugins.go).
	Plugins map[string]any `toml:"plugins"`
	// Permissions are [permissions.<group>] tables of permission nodes.
	Permissions map[string]any `toml:"permissions"`

	Broadcast struct {
		HostName       string   `toml:"host-name"`
		WorldName      string   `toml:"world-name"`
		Name           string   `toml:"name"`
		TokenFile      string   `toml:"token-file"`
		Admins         []string `toml:"admins"`
		Moderators     []string `toml:"moderators"`
		Protected      []string `toml:"protected"`
		AcceptFriends  *bool    `toml:"accept-friends"`
		ListingToggle  *bool    `toml:"listing-toggle"`
		AllowedXUIDs   []string `toml:"allowed-xuids"`
		UpdateInterval int      `toml:"update-interval-seconds"`
		Server         string   `toml:"server"`
		PlayerCount    string   `toml:"player-count"`
		OnlyAllowed    bool     `toml:"only-allowed"`
		Extra          []struct {
			Name          string   `toml:"name"`
			TokenFile     string   `toml:"token-file"`
			HostName      string   `toml:"host-name"`
			WorldName     string   `toml:"world-name"`
			Invites       bool     `toml:"invites"`
			AcceptFriends *bool    `toml:"accept-friends"`
			Protocol      int32    `toml:"protocol"`
			Version       string   `toml:"version"`
			Server        string   `toml:"server"`
			PlayerCount   string   `toml:"player-count"`
			OnlyAllowed   bool     `toml:"only-allowed"`
			Inviter       string   `toml:"inviter"`
			Inviters      []string `toml:"inviters"`
			Members       []string `toml:"members"`
		} `toml:"extra"`
	} `toml:"broadcast"`

	Advanced struct {
		SeamlessSwitches        *bool  `toml:"seamless-switches"`
		ControlPort             int    `toml:"control-port"`
		Compression             string `toml:"compression"`
		CompressionThreshold    int    `toml:"compression-threshold"`
		DisableClientEncryption bool   `toml:"disable-client-encryption"`
		NetherNetEncryption     bool   `toml:"nethernet-encryption"`
		NetherNetUDPPort        int    `toml:"nethernet-udp-port"`
		NetherNetIPv6           *bool  `toml:"nethernet-ipv6"`
		Protocol                *int32 `toml:"protocol"` // 0 is a value: every version may try
		Version                 string `toml:"version"`
		NetworkDir              string `toml:"network-dir"`
		RejoinAddress           string `toml:"rejoin-address"`
		WorldJoinNonce          *bool  `toml:"world-join-nonce"`
		LibraryLogins           string `toml:"library-logins"`
		CrossServerChat         bool   `toml:"cross-server-chat"`
		Moderation              *bool  `toml:"moderation"`
		Kick                    string `toml:"kick"`
		LoginRateLimit          int    `toml:"login-ratelimit"`
		PacketsPerSecond        int    `toml:"packets-per-second"`
		PacketWindow            int    `toml:"packet-window"`
		PacketBurst             int    `toml:"packet-burst"`
		SessionsPerIP           int    `toml:"sessions-per-ip"`
		ACMEHTTPAddress         string `toml:"acme-http-address"`
		FakePlayerCount         int    `toml:"fake-player-count"`
		FakePlayerDrift         *struct {
			Min     int `toml:"min"`
			Max     int `toml:"max"`
			MaxStep int `toml:"max-step"`
		} `toml:"fake-player-drift"`
	} `toml:"advanced"`
}

// loadBeaconConfig loads beacon.toml, converting a config.json first if that is all there is, or
// writing the default beacon.toml if there is neither.
func loadBeaconConfig() (FileConfig, error) {
	if _, err := os.Stat(tomlConfigFile); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(legacyConfigFile); err == nil {
			if err := migrateLegacyConfig(); err != nil {
				return FileConfig{}, fmt.Errorf("converting %s to %s: %w", legacyConfigFile, tomlConfigFile, err)
			}
		} else {
			if err := os.WriteFile(tomlConfigFile, []byte(renderTOML(defaultTemplateValues())), 0o644); err != nil {
				return FileConfig{}, err
			}
			configCreated = true
		}
	}
	b, err := os.ReadFile(tomlConfigFile)
	if err != nil {
		return FileConfig{}, err
	}
	var t tomlConfig
	if err := toml.Unmarshal(b, &t); err != nil {
		return FileConfig{}, fmt.Errorf("%s: %w", tomlConfigFile, err)
	}
	return t.fileConfig()
}

// fileConfig translates beacon.toml into the FileConfig the program runs on.
func (t tomlConfig) fileConfig() (FileConfig, error) {
	bridge.TrustSkins.Store(t.TrustSkins == nil || *t.TrustSkins) // applied at start and on every reload
	cfg := defaultConfig()
	cfg.Protocol, cfg.Version = protocol.CurrentProtocol, protocol.CurrentVersion
	if v := t.Advanced.Protocol; v != nil {
		cfg.Protocol = *v
		if t.Advanced.Version != "" {
			cfg.Version = t.Advanced.Version
		}
	}
	if t.MOTD != "" {
		cfg.WorldName = t.MOTD
	}
	cfg.HostName = cfg.WorldName
	cfg.FriendsWorldName = t.Broadcast.WorldName
	if n := strings.TrimSpace(t.Broadcast.Name); n != "" {
		mainWorld = n
	}
	if t.Broadcast.HostName != "" {
		cfg.HostName = t.Broadcast.HostName
	}
	if t.ShowMaxPlayers > 0 {
		cfg.MaxPlayers = t.ShowMaxPlayers
	}
	if t.MaxPlayers < 0 {
		return FileConfig{}, fmt.Errorf("max-players must be 0 (no cap) or more")
	}
	cfg.PlayerCap = t.MaxPlayers
	cfg.Admins = t.Broadcast.Admins
	cfg.Moderators = t.Broadcast.Moderators
	cfg.Protected = t.Broadcast.Protected
	cfg.NoFriendAccept = t.Broadcast.AcceptFriends != nil && !*t.Broadcast.AcceptFriends
	cfg.ListingToggle = t.Broadcast.ListingToggle == nil || *t.Broadcast.ListingToggle // on unless turned off
	cfg.AllowedXUIDs = t.Broadcast.AllowedXUIDs
	cfg.FirstServer = t.Broadcast.Server
	pc, err := playerCountMode(t.Broadcast.PlayerCount)
	if err != nil {
		return FileConfig{}, fmt.Errorf("[broadcast] %w", err)
	}
	cfg.PlayerCount = pc
	cfg.OnlyAllowed = t.Broadcast.OnlyAllowed
	if t.Broadcast.UpdateInterval > 0 {
		cfg.UpdateIntervalSeconds = t.Broadcast.UpdateInterval
	}
	for i, e := range t.Broadcast.Extra {
		name := e.Name
		if name == "" {
			name = fmt.Sprintf("extra-%d", i+1)
		}
		pc, err := playerCountMode(e.PlayerCount)
		if err != nil {
			return FileConfig{}, fmt.Errorf("[[broadcast.extra]] %s: %w", name, err)
		}
		cfg.ExtraBroadcasts = append(cfg.ExtraBroadcasts, BroadcastConfig{
			Name: name, TokenFile: e.TokenFile, HostName: e.HostName, WorldName: e.WorldName,
			Invites: e.Invites, NoFriendAccept: e.AcceptFriends != nil && !*e.AcceptFriends,
			Protocol: e.Protocol, Version: e.Version, Server: e.Server, PlayerCount: pc, OnlyAllowed: e.OnlyAllowed,
			Inviter: e.Inviter, Inviters: e.Inviters, Members: e.Members,
		})
	}

	a := t.Advanced
	// The primary broadcast's invite controls are always on the control port, as with config.json.
	cfg.BroadcastName, cfg.InvitesEnabled = primaryBroadcast, true
	cfg.ControlPort = 7777
	if a.ControlPort > 0 {
		cfg.ControlPort = a.ControlPort
	}
	if a.Compression != "" {
		cfg.Compression = a.Compression
	}
	if a.CompressionThreshold > 0 {
		cfg.CompressionThreshold = a.CompressionThreshold
	}
	cfg.DisableClientEncryption = a.DisableClientEncryption
	cfg.NetherNetEncryption, cfg.NetherNetIPv6 = a.NetherNetEncryption, a.NetherNetIPv6 == nil || *a.NetherNetIPv6
	if p := a.NetherNetUDPPort; p < 0 || p > 65535 {
		return FileConfig{}, fmt.Errorf("nethernet-udp-port %d is not a port (0: a random one per player)", p)
	}
	cfg.NetherNetUDPPort = a.NetherNetUDPPort
	cfg.NetworkDir, cfg.RejoinAddress = a.NetworkDir, a.RejoinAddress
	cfg.NoWorldJoinNonce = a.WorldJoinNonce != nil && !*a.WorldJoinNonce
	switch strings.ToLower(strings.TrimSpace(a.LibraryLogins)) {
	case "", "refuse":
		bridge.LibraryLogins.Store(bridge.LibraryRefuse)
	case "log":
		bridge.LibraryLogins.Store(bridge.LibraryLog)
	case "off":
		bridge.LibraryLogins.Store(bridge.LibraryOff)
	default:
		return FileConfig{}, fmt.Errorf("[advanced] library-logins = %q: want \"refuse\", \"log\" or \"off\"", a.LibraryLogins)
	}
	cfg.CrossServerChat = a.CrossServerChat
	cfg.Moderation = a.Moderation == nil || *a.Moderation
	cfg.Kick = a.Kick
	cfg.LoginRateLimit, cfg.PacketsPerSecond, cfg.SessionsPerIP = a.LoginRateLimit, a.PacketsPerSecond, a.SessionsPerIP
	cfg.SeamlessSwitches = a.SeamlessSwitches == nil || *a.SeamlessSwitches // on unless set false
	cfg.PacketWindow, cfg.PacketBurst = a.PacketWindow, a.PacketBurst
	switch p := strings.ToLower(strings.TrimSpace(t.PingPassthrough)); p {
	case "", "off", "motd", "players", "all":
		cfg.PingPassthrough = p
	default:
		return FileConfig{}, fmt.Errorf("ping-passthrough %q: use \"off\", \"motd\", \"players\" or \"all\"", t.PingPassthrough)
	}
	cfg.ACMEHTTPAddress = a.ACMEHTTPAddress
	cfg.FakePlayerCount = a.FakePlayerCount
	if d := a.FakePlayerDrift; d != nil {
		cfg.FakePlayerDrift = &PlayerDriftConfig{Min: d.Min, Max: d.Max, MaxStep: d.MaxStep}
	}

	if cfg.PluginsDir, cfg.Plugins, err = t.pluginsConfig(); err != nil {
		return FileConfig{}, err
	}
	if cfg.Permissions, err = plugins.ParseGroups(t.Permissions); err != nil {
		return FileConfig{}, err
	}

	mode := strings.ToLower(strings.TrimSpace(t.Mode))
	servers, try, err := t.parseServers()
	if err != nil {
		return FileConfig{}, err
	}
	if len(servers) == 0 {
		return FileConfig{}, fmt.Errorf("%s has no servers: add one under [servers], e.g. lobby = \"127.0.0.1:19133\"", tomlConfigFile)
	}
	def := servers[0].Name
	if len(try) > 0 {
		def = try[0]
	}

	switch mode {
	case "", modeRelay:
		cfg.BackendTransport = bridge.TransportNetherNet
		cfg.Servers, cfg.DefaultServer = servers, def
		cfg.Try, cfg.ForcedHosts = try, t.ForcedHosts
		if len(cfg.Try) == 0 {
			cfg.Try = []string{def}
		}
		if t.Bind != "" {
			cfg.RelayDirectIP, cfg.RelayDirectIPListenAddress = true, t.Bind
			// A bind on this machine only (something like nginx faces the players) is private, so the
			// control API shares it. A public bind never carries it: it keeps its own local port.
			cfg.ControlOnDirectIP = isLoopback(t.Bind)
			cfg.TLSDomain, cfg.TLSCert, cfg.TLSKey = t.Domain, t.TLSCert, t.TLSKey
		} else if t.Domain != "" || t.TLSCert != "" {
			cfg.Notes = append(cfg.Notes, "domain and tls-cert are only used with bind (joining by address)")
		}
		// Every login Beacon sends a server is signed (the forwarding package).
		if cfg.ForwardingSecret, err = forwardingSecret(t.ForwardingSecretFile); err != nil {
			return FileConfig{}, err
		}
		for _, s := range servers {
			if !isLoopback(s.Address) {
				cfg.Notes = append(cfg.Notes, fmt.Sprintf("WARNING: server %s is on another machine: let only Beacon reach %s (firewall), "+
					"since the server takes logins without its own Xbox check, and have it check Beacon's signature (the forwarding package)", s.Name, s.Address))
			}
		}
	case modeRelayless:
		// Players connect straight to the backend, so there is one server and nothing to forward.
		s := serverNamed(servers, def)
		if bridge.GameTransport(s.Transport) {
			return FileConfig{}, fmt.Errorf("server %s: relayless mode needs a NetherNet backend (its players connect to it over NetherNet); this one is set to %s", s.Name, s.Transport)
		}
		cfg.BackendTransport = bridge.TransportNetherNetNoRelay
		cfg.ServerAddress = s.Address
		if len(servers) > 1 {
			cfg.Notes = append(cfg.Notes, fmt.Sprintf("relayless mode uses one server (%s); the others need mode = \"relay\"", s.Name))
		}
		if t.Bind != "" || t.Domain != "" || t.TLSCert != "" {
			cfg.Notes = append(cfg.Notes, "bind, domain and tls-cert are not used in relayless mode: direct-IP players connect to the server itself")
		}
	default:
		return FileConfig{}, fmt.Errorf("mode %q: use \"relay\" or \"relayless\"", t.Mode)
	}
	resolveServerAddress(&cfg, nil)
	return cfg, nil
}

// parseServers reads [servers]: plain addresses, tables and the try list. Servers come out in try
// order first, then the rest by name, so the order does not depend on map iteration. A server is
// NetherNet unless it says transport = "raknet".
func (t tomlConfig) parseServers() ([]bridge.ServerConfig, []string, error) {
	var try []string
	byName := map[string]bridge.ServerConfig{}
	for name, v := range t.Servers {
		if name == "try" {
			list, ok := v.([]any)
			if !ok {
				return nil, nil, errors.New(`[servers] try must be a list, e.g. try = ["lobby"]`)
			}
			for _, x := range list {
				s, _ := x.(string)
				try = append(try, s)
			}
			continue
		}
		s := bridge.ServerConfig{Name: name, Hold: defaultHold}
		switch v := v.(type) {
		case string:
			s.Address = v
		case map[string]any:
			s.Address, _ = v["address"].(string)
			s.Transport, _ = v["transport"].(string)
			s.Protocols = int32List(v["protocols"])
			s.Native = int32List(v["native"])
			if err := parseHold(&s, v); err != nil {
				return nil, nil, fmt.Errorf("server %s: %w", name, err)
			}
			switch rp := v["resource-packs"].(type) {
			case nil:
			case bool:
				s.NoPacks = !rp
			case string:
				switch strings.ToLower(strings.TrimSpace(rp)) {
				case "true", "":
				case "false":
					s.NoPacks = true
				case "on-join":
					s.PacksOnJoin = true // its packs only for players joining to go there
				default:
					return nil, nil, fmt.Errorf(`server %s: resource-packs %q: use true, false or "on-join"`, name, rp)
				}
			default:
				return nil, nil, fmt.Errorf(`server %s: resource-packs: use true, false or "on-join"`, name)
			}
			switch k := v["keep-player-packs"].(type) {
			case nil:
			case bool:
				s.KeepPlayerPacks = k // players' own global packs stay on, under this server's
			default:
				return nil, nil, fmt.Errorf("server %s: keep-player-packs: use true or false", name)
			}
			switch g := v["client-side-generation"].(type) {
			case nil:
			case bool:
				s.ClientSideGeneration = g
			default:
				return nil, nil, fmt.Errorf("server %s: client-side-generation: use true or false", name)
			}
			if j, ok := v["java-native"].(bool); ok && j {
				s.JavaNative = true
			}
			switch a := v["java-address"].(type) {
			case nil:
			case string:
				if _, _, err := net.SplitHostPort(a); err != nil {
					return nil, nil, fmt.Errorf("server %s: java-address: use host:port", name)
				}
				s.JavaAddress = a
			default:
				return nil, nil, fmt.Errorf("server %s: java-address: use \"host:port\"", name)
			}
			if e, ok := v["encryption"].(bool); ok && !e {
				s.NoEncryption = true
			}
			if c, ok := v["compression"].(bool); ok && !c {
				s.NoCompression = true
			}
			if l, ok := v["allowed"].([]any); ok {
				for _, x := range l {
					if x, ok := x.(string); ok && x != "" {
						s.Allowed = append(s.Allowed, x)
					}
				}
			}
			if f, ok := v["forwarding"].(string); ok {
				switch strings.ToLower(f) {
				case "", "beacon":
				case bridge.ForwardingEndstone:
					s.Forwarding = bridge.ForwardingEndstone
				default:
					return nil, nil, fmt.Errorf(`server %s: forwarding %q: use "endstone" (Endstone's [proxies.endgate]), or leave it out`, name, f)
				}
			}
		default:
			return nil, nil, fmt.Errorf(`server %s: give an address ("host:port") or a table with address = "host:port"`, name)
		}
		if s.Address == "" {
			return nil, nil, fmt.Errorf("server %s has no address", name)
		}
		for _, x := range s.Allowed {
			if strings.TrimLeft(x, "0123456789") != "" {
				return nil, nil, fmt.Errorf("server %s: allowed takes XUIDs, not %q", name, x)
			}
		}
		switch strings.ToLower(s.Transport) {
		case "", bridge.TransportNetherNet:
			s.Transport = ""
		case bridge.TransportRakNet:
			s.Transport = bridge.TransportRakNet
		case bridge.TransportTCP:
			s.Transport = bridge.TransportTCP
		default:
			return nil, nil, fmt.Errorf("server %s: transport %q: use \"nethernet\" (default), \"raknet\" or \"tcp\"", name, s.Transport)
		}
		if (s.NoEncryption || s.NoCompression) && s.Transport != bridge.TransportTCP {
			return nil, nil, fmt.Errorf("server %s: encryption = false and compression = false need transport = \"tcp\"", name)
		}
		byName[name] = s
	}
	var out []bridge.ServerConfig
	for _, name := range try {
		s, ok := byName[name]
		if !ok {
			return nil, nil, fmt.Errorf("[servers] try names %q, which is not a server", name)
		}
		out = append(out, s)
		delete(byName, name)
	}
	rest := make([]string, 0, len(byName))
	for name := range byName {
		rest = append(rest, name)
	}
	slices.Sort(rest)
	for _, name := range rest {
		out = append(out, byName[name])
	}
	return out, try, nil
}

// int32List reads a TOML list of numbers, such as protocols = [2193, 2225].
func int32List(v any) []int32 {
	list, _ := v.([]any)
	var out []int32
	for _, x := range list {
		if n, ok := x.(int64); ok {
			out = append(out, int32(n))
		}
	}
	return out
}

func serverNamed(servers []bridge.ServerConfig, name string) bridge.ServerConfig {
	for _, s := range servers {
		if s.Name == name {
			return s
		}
	}
	return servers[0]
}

// forwardingSecret reads the forwarding secret: BEACON_FORWARDING_SECRET if set, else the file,
// which is created with a random secret if it does not exist yet.
func forwardingSecret(file string) ([]byte, error) {
	if v := strings.TrimSpace(os.Getenv("BEACON_FORWARDING_SECRET")); v != "" {
		return []byte(v), nil
	}
	if file == "" {
		file = "forwarding.secret"
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		b = []byte(base64.RawURLEncoding.EncodeToString(raw))
		if err := os.WriteFile(file, append(b, '\n'), 0o600); err != nil {
			return nil, err
		}
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	if b = bytes.TrimSpace(b); len(b) == 0 {
		return nil, fmt.Errorf("%s is empty: delete it and Beacon makes a new secret", file)
	}
	return b, nil
}

// isLoopback reports whether a server address is on this machine.
func isLoopback(addr string) bool {
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(addr, "http://"), "https://"), "/")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// templateValues fills default-beacon.toml.
type templateValues struct {
	Mode, Bind, MOTD, HostName string
	ShowMaxPlayers             int
	Servers                    []bridge.ServerConfig
	Try                        []string
	Admins                     []string
	AcceptFriends              bool
	ListingToggle              bool
	Server                     string
	PlayerCount                string
	Extra                      []BroadcastConfig
	ControlPort                int
	DisableClientEncryption    bool
	NetworkDir, RejoinAddress  string
	CrossServerChat            bool
	SeamlessSwitches           bool
	FakePlayerCount            int
	FakePlayerDrift            *PlayerDriftConfig
}

func defaultTemplateValues() templateValues {
	return templateValues{
		Mode: modeRelay, Bind: "0.0.0.0:19132", MOTD: "A Beacon Server", ShowMaxPlayers: 20,
		Servers:       []bridge.ServerConfig{{Name: "lobby", Address: "127.0.0.1:19133"}},
		Try:           []string{"lobby"},
		AcceptFriends: true, ControlPort: 7777, SeamlessSwitches: true,
	}
}

func renderTOML(v templateValues) string {
	tmpl := template.Must(template.New("beacon.toml").Funcs(template.FuncMap{"q": tomlQuote, "list": tomlList}).Parse(defaultTOMLTemplate))
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, v); err != nil {
		panic(err) // the template is embedded, so this is a programming error
	}
	return buf.String()
}

// tomlQuote writes s as a TOML basic string ("..."), the quoting velocity.toml uses.
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlList(l []string) string {
	q := make([]string, len(l))
	for i, s := range l {
		q[i] = tomlQuote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// migrateLegacyConfig writes beacon.toml from config.json and renames config.json, so it is read
// once.
func migrateLegacyConfig() error {
	old, err := loadConfig(legacyConfigFile)
	if err != nil {
		return err
	}
	v := templateValues{
		MOTD: old.WorldName, HostName: old.HostName, ShowMaxPlayers: old.MaxPlayers,
		Admins: old.Admins, AcceptFriends: !old.NoFriendAccept, ListingToggle: old.ListingToggle,
		Extra: old.ExtraBroadcasts, ControlPort: old.ControlPort,
		DisableClientEncryption: old.DisableClientEncryption,
		SeamlessSwitches:        old.SeamlessSwitches,
		NetworkDir:              old.NetworkDir, RejoinAddress: old.RejoinAddress,
		FakePlayerCount: old.FakePlayerCount, FakePlayerDrift: old.FakePlayerDrift,
	}
	// nether2rak always served the chat routes; a converted config keeps them.
	v.CrossServerChat = true
	if old.HostName == old.WorldName {
		v.HostName = ""
	}
	if old.RelayDirectIP {
		v.Bind = old.RelayDirectIPListenAddress
	}
	switch {
	case len(old.Servers) > 0:
		v.Mode, v.Servers = modeRelay, old.Servers
		def := old.DefaultServer
		if def == "" {
			def = old.Servers[0].Name
		}
		v.Try = []string{def}
	case strings.EqualFold(old.BackendTransport, bridge.TransportNetherNetNoRelay):
		v.Mode = modeRelayless
		v.Servers = []bridge.ServerConfig{{Name: "main", Address: "http://" + strings.TrimPrefix(old.NetherNetBackendAddress, "http://")}}
		v.Try = []string{"main"}
	default:
		v.Mode = modeRelay
		s := bridge.ServerConfig{Name: "main", Address: old.ServerAddress, Transport: bridge.TransportRakNet}
		if usesNetherNet(old) {
			s = bridge.ServerConfig{Name: "main", Address: "http://" + strings.TrimPrefix(old.NetherNetBackendAddress, "http://")}
		}
		v.Servers, v.Try = []bridge.ServerConfig{s}, []string{"main"}
	}
	if err := os.WriteFile(tomlConfigFile, []byte(renderTOML(v)), 0o644); err != nil {
		return err
	}
	return os.Rename(legacyConfigFile, legacyConfigFile+".migrated")
}

// playerCountMode checks a player-count setting: "world", "server" or "network" (empty: unset).
func playerCountMode(v string) (string, error) {
	switch pc := strings.ToLower(strings.TrimSpace(v)); pc {
	case "", "world", "server", "network":
		return pc, nil
	default:
		return "", fmt.Errorf("player-count = %q: use \"world\", \"server\" or \"network\"", v)
	}
}
