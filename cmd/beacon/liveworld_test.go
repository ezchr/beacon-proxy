package main

import (
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetLiveWorlds() { liveWorlds = sync.Map{} }

func reloadTestConfig() FileConfig {
	return FileConfig{
		WorldName: "motd", HostName: "Host", FriendsWorldName: "My World", MaxPlayers: 20,
		PlayerCount: "server", FirstServer: "pvp",
		ExtraBroadcasts: []BroadcastConfig{{Name: "skygen", TokenFile: "tokens/skygen.json", WorldName: "Sky World", Server: "skygen"}},
	}
}

func TestReloadWorldsAppliesFriendsTabSettings(t *testing.T) {
	resetLiveWorlds()
	cur := reloadTestConfig()
	// The running broadcasts registered their settings at start.
	primary := liveWorldFor(primaryBroadcast, cur)
	_, curWorlds, _ := worldsOf(cur)
	extra := liveWorldFor("skygen", curWorlds["skygen"].apply(cur))

	next := reloadTestConfig()
	next.FriendsWorldName, next.HostName, next.MaxPlayers, next.PlayerCount = "Our Network", "Alex", 50, "network"
	next.ExtraBroadcasts[0].Server = "lobby"
	next.ExtraBroadcasts[0].HostName = "Sky"

	out := reloadWorlds(cur, next, []string{"pvp", "skygen", "lobby"})
	got := strings.Join(out, "\n")
	for _, want := range []string{`world-name "My World" -> "Our Network"`, `host-name "Host" -> "Alex"`,
		`player-count "server" -> "network"`, "show-max-players 20 -> 50", `Friends tab skygen: host-name "Host" -> "Sky", server "skygen" -> "lobby"`} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if s := primary.settings(); s.WorldName != "Our Network" || s.HostName != "Alex" || s.MaxPlayers != 50 || s.PlayerCount != "network" || s.Server != "pvp" {
		t.Errorf("primary settings = %+v", s)
	}
	if s := extra.settings(); s.Server != "lobby" || s.WorldName != "Sky World" {
		t.Errorf("extra settings = %+v", s)
	}
	// The session updaters were poked, once each.
	for name, w := range map[string]*liveWorld{"primary": primary, "skygen": extra} {
		select {
		case <-w.poke:
		default:
			t.Errorf("%s not poked", name)
		}
	}
	// Reloading the same file again changes nothing and pokes nobody.
	if out := reloadWorlds(next, next, nil); len(out) != 0 {
		t.Errorf("second reload: %q", out)
	}
	select {
	case <-primary.poke:
		t.Error("poked without a change")
	default:
	}
}

func TestReloadWorldsNewBroadcastStartsWithItsSettings(t *testing.T) {
	resetLiveWorlds()
	cur := reloadTestConfig()
	next := reloadTestConfig()
	next.ExtraBroadcasts = append(next.ExtraBroadcasts, BroadcastConfig{Name: "new", TokenFile: "tokens/new.json", WorldName: "New"})
	out := reloadWorlds(cur, next, nil)
	if len(out) != 0 {
		t.Errorf("output: %q", out)
	}
	if s := liveWorldFor("new", cur).settings(); s.WorldName != "New" {
		t.Errorf("new world settings %+v", s)
	}
}

// fakeExtras records which broadcasts run and how each one ended.
type fakeExtras struct {
	mu      sync.Mutex
	running map[string]string // name -> token file
	ended   []string          // "name token cause"
}

func (f *fakeExtras) start(ctx context.Context, b BroadcastConfig) {
	f.mu.Lock()
	f.running[b.Name] = b.TokenFile
	f.mu.Unlock()
	<-ctx.Done()
	f.mu.Lock()
	if f.running[b.Name] == b.TokenFile {
		delete(f.running, b.Name)
	}
	f.ended = append(f.ended, b.Name+" "+b.TokenFile+" "+context.Cause(ctx).Error())
	f.mu.Unlock()
}

func (f *fakeExtras) wait(t *testing.T, want map[string]string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		ok := maps.Equal(f.running, want)
		got := maps.Clone(f.running)
		f.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("running %v, want %v", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExtraSetReloadSwapsAccounts(t *testing.T) {
	resetLiveWorlds()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeExtras{running: map[string]string{}}
	set := newExtraSet(f.start)
	set.launch(ctx, BroadcastConfig{Name: "skygen", TokenFile: "a.json"}, nil)
	set.launch(ctx, BroadcastConfig{Name: "old", TokenFile: "o.json"}, nil)
	f.wait(t, map[string]string{"skygen": "a.json", "old": "o.json"})
	liveWorldFor("old", FileConfig{})

	out := set.reload(ctx, []BroadcastConfig{{Name: "skygen", TokenFile: "b.json"}, {Name: "fresh", TokenFile: "f.json"}})
	f.wait(t, map[string]string{"skygen": "b.json", "fresh": "f.json"})
	got := strings.Join(out, "\n")
	for _, want := range []string{"skygen: account a.json -> b.json", "fresh: new world", "old: removed"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	f.mu.Lock()
	ended := strings.Join(f.ended, "\n")
	f.mu.Unlock()
	for _, want := range []string{"skygen a.json " + errBroadcastStopped.Error(), "old o.json " + errBroadcastStopped.Error()} {
		if !strings.Contains(ended, want) {
			t.Errorf("ended lacks %q:\n%s", want, ended)
		}
	}
	if _, ok := liveWorlds.Load("old"); ok {
		t.Error("removed world kept its live settings")
	}
	if n := set.names(); !slices.Equal(n, []string{"fresh", "skygen"}) {
		t.Errorf("names %v", n)
	}
	// Same accounts again: nothing restarts.
	if out := set.reload(ctx, []BroadcastConfig{{Name: "skygen", TokenFile: "b.json"}, {Name: "fresh", TokenFile: "f.json"}}); len(out) != 0 {
		t.Errorf("no-op reload: %q", out)
	}
}

func TestReleaseXUID(t *testing.T) {
	if _, ok := claimXUID("x1", "a"); !ok {
		t.Fatal("claim")
	}
	releaseXUID("x1", "b") // not b's: kept
	if _, ok := claimXUID("x1", "b"); ok {
		t.Fatal("released by another broadcast")
	}
	releaseXUID("x1", "a")
	if _, ok := claimXUID("x1", "b"); !ok {
		t.Fatal("not released")
	}
	releaseXUID("x1", "b")
}

func TestReloadWorldsUnknownServer(t *testing.T) {
	resetLiveWorlds()
	cur := reloadTestConfig()
	next := reloadTestConfig()
	next.FirstServer = "nope"
	out := reloadWorlds(cur, next, []string{"pvp", "skygen"})
	if !strings.Contains(strings.Join(out, "\n"), `server "nope" is not in [servers]`) {
		t.Errorf("output: %q", out)
	}
}

// A reload before an extra broadcast has signed in is what it starts with.
func TestReloadBeforeBroadcastStarts(t *testing.T) {
	resetLiveWorlds()
	cur := reloadTestConfig()
	next := reloadTestConfig()
	next.ExtraBroadcasts[0].WorldName = "Later"
	reloadWorlds(cur, next, nil)
	if s := liveWorldFor("skygen", cur).settings(); s.WorldName != "Later" {
		t.Errorf("extra started with %+v", s)
	}
}

// Switching player-count away from "world" stops showing the world's own count.
func TestAdvertisedPlayersFollowsMode(t *testing.T) {
	cfg := FileConfig{WorldPlayers: new(atomic.Int64), ReadPlayers: new(atomic.Int64), PlayerCount: "world"}
	cfg.WorldPlayers.Store(3)
	cfg.ReadPlayers.Store(9)
	if got := advertisedPlayers(cfg); got != 3 {
		t.Fatalf("world mode: %d", got)
	}
}

func TestOnlyAllowedConfig(t *testing.T) {
	inDir(t)
	_ = os.WriteFile(tomlConfigFile, []byte(`
mode = "relay"
[servers]
cpvp = { address = "127.0.0.1:19142", allowed = ["1"] }
pvp = "127.0.0.1:19133"
try = ["pvp"]
[broadcast]
server = "cpvp"
only-allowed = true
[[broadcast.extra]]
name = "skygen"
token-file = "tokens/skygen.json"
server = "pvp"
[[broadcast.extra]]
name = "closed"
token-file = "tokens/closed.json"
only-allowed = true
`), 0o644)
	cfg, err := loadBeaconConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.OnlyAllowed || cfg.ExtraBroadcasts[0].OnlyAllowed || !cfg.ExtraBroadcasts[1].OnlyAllowed {
		t.Fatalf("only-allowed: %v %+v", cfg.OnlyAllowed, cfg.ExtraBroadcasts)
	}
	// Extras do not inherit it from [broadcast].
	if cfg.ExtraBroadcasts[0].forBroadcast(cfg).OnlyAllowed {
		t.Fatal("extra inherited only-allowed")
	}
	// It reloads like the other world settings.
	resetLiveWorlds()
	next := cfg
	next.OnlyAllowed = false
	out := reloadWorlds(cfg, next, nil)
	if !strings.Contains(strings.Join(out, "\n"), "only-allowed true -> false") {
		t.Errorf("output %q", out)
	}
	if liveWorldFor(primaryBroadcast, cfg).settings().OnlyAllowed {
		t.Error("not applied")
	}
}
