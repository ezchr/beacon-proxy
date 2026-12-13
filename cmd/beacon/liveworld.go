package main

import (
	"cmp"
	"fmt"
	"strings"
	"sync"
)

// worldSettings are the Friends-tab settings of one broadcast that /beacon reload changes while it
// runs: its session is updated in place, so players stay connected.
type worldSettings struct {
	HostName    string
	WorldName   string // as shown: [broadcast] world-name, or else the motd
	MaxPlayers  int    // show-max-players
	PlayerCount string // "world", "server" or "network"
	Server      string // the server its players join first
	OnlyAllowed bool   // refuse players its server does not allow
}

func worldSettingsOf(cfg FileConfig) worldSettings {
	return worldSettings{
		HostName:    cfg.HostName,
		WorldName:   cmp.Or(cfg.FriendsWorldName, cfg.WorldName),
		MaxPlayers:  cfg.MaxPlayers,
		PlayerCount: cfg.PlayerCount,
		Server:      cfg.FirstServer,
		OnlyAllowed: cfg.OnlyAllowed,
	}
}

// apply is cfg with these settings in place.
func (s worldSettings) apply(cfg FileConfig) FileConfig {
	cfg.HostName = s.HostName
	cfg.WorldName, cfg.FriendsWorldName = s.WorldName, ""
	cfg.MaxPlayers = s.MaxPlayers
	cfg.PlayerCount = s.PlayerCount
	cfg.FirstServer = s.Server
	cfg.OnlyAllowed = s.OnlyAllowed
	return cfg
}

// changes lists what differs from old, for the reload output.
func (s worldSettings) changes(old worldSettings) []string {
	var out []string
	str := func(name, a, b string) {
		if a != b {
			out = append(out, fmt.Sprintf("%s %q -> %q", name, a, b))
		}
	}
	str("world-name", old.WorldName, s.WorldName)
	str("host-name", old.HostName, s.HostName)
	str("server", old.Server, s.Server)
	str("player-count", cmp.Or(old.PlayerCount, "world"), cmp.Or(s.PlayerCount, "world"))
	if old.OnlyAllowed != s.OnlyAllowed {
		out = append(out, fmt.Sprintf("only-allowed %t -> %t", old.OnlyAllowed, s.OnlyAllowed))
	}
	if old.MaxPlayers != s.MaxPlayers {
		out = append(out, fmt.Sprintf("show-max-players %d -> %d", old.MaxPlayers, s.MaxPlayers))
	}
	return out
}

// liveWorld is one broadcast's current settings. The session updater reads them on every update;
// reload sets them and pokes the updater so the Friends tab changes at once.
type liveWorld struct {
	mu   sync.Mutex
	s    worldSettings
	poke chan struct{}
}

var liveWorlds sync.Map // broadcast name -> *liveWorld

// liveWorldFor is the broadcast's live settings, made from cfg the first time. A reload that ran
// before the broadcast started (an extra still signing in) has already stored its settings.
func liveWorldFor(name string, cfg FileConfig) *liveWorld {
	w, _ := liveWorlds.LoadOrStore(name, &liveWorld{s: worldSettingsOf(cfg), poke: make(chan struct{}, 1)})
	return w.(*liveWorld)
}

func (w *liveWorld) settings() worldSettings {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.s
}

// set stores s and returns what changed; on a change the session updater is poked.
func (w *liveWorld) set(s worldSettings) []string {
	w.mu.Lock()
	changed := s.changes(w.s)
	w.s = s
	w.mu.Unlock()
	if len(changed) > 0 {
		select {
		case w.poke <- struct{}{}:
		default: // an update is already pending
		}
	}
	return changed
}

// worldsOf is every broadcast of cfg with its Friends-tab settings, the primary first.
func worldsOf(cfg FileConfig) (names []string, settings map[string]worldSettings, accounts []string) {
	settings = map[string]worldSettings{primaryBroadcast: worldSettingsOf(cfg)}
	names = []string{primaryBroadcast}
	extras, _ := resolveBroadcasts(cfg)
	for _, b := range extras {
		names = append(names, b.Name)
		settings[b.Name] = worldSettingsOf(b.forBroadcast(cfg))
		accounts = append(accounts, b.Name+"="+b.TokenFile)
	}
	return names, settings, accounts
}

// reloadWorlds applies next's Friends-tab settings to every broadcast next has. One that is not
// running yet (new, or still signing in) starts with them.
func reloadWorlds(cur, next FileConfig, knownServers []string) []string {
	_, have, _ := worldsOf(cur)
	names, want, _ := worldsOf(next)
	var out []string
	for _, name := range names {
		s := want[name]
		start, ok := have[name]
		if !ok {
			start = s
		}
		w := liveWorldFor(name, start.apply(cur))
		if changed := w.set(s); len(changed) > 0 {
			out = append(out, fmt.Sprintf("Friends tab %s: %s", name, strings.Join(changed, ", ")))
		}
		if s.Server != "" && knownServers != nil && !containsFold(knownServers, s.Server) {
			out = append(out, fmt.Sprintf("Friends tab %s: server %q is not in [servers]: its players join the default server", name, s.Server))
		}
	}
	return out
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
