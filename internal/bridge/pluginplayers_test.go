package bridge

import (
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeActions records what Beacon asks of plugins.
type fakeActions struct {
	mu    sync.Mutex
	kicks map[string]string
	msgs  map[string][]string
	moves map[string]string
}

func (f *fakeActions) Kick(xuid, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kicks[xuid] = reason
	return nil
}
func (f *fakeActions) Message(xuid string, lines ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs[xuid] = append(f.msgs[xuid], lines...)
	return nil
}
func (f *fakeActions) Move(xuid, server string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves[xuid] = server
	return nil
}

const (
	ppAdmin  = "2535400000000001"
	ppMod    = "2535400000000002"
	ppPlayer = "2535400000000003"
)

func pluginTestNetwork(t *testing.T) (*Network, *fakeActions) {
	t.Helper()
	f := &fakeActions{kicks: map[string]string{}, msgs: map[string][]string{}, moves: map[string]string{}}
	old := PluginPlayerActions
	PluginPlayerActions = f
	SetModerators([]string{ppMod})
	t.Cleanup(func() {
		PluginPlayerActions = old
		SetModerators(nil)
		for _, p := range pluginPlayerList() {
			(&Network{}).PluginPlayerLeave(p.XUID)
		}
	})
	n := &Network{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Dir: t.TempDir(), Admins: map[string]bool{ppAdmin: true},
		Servers: []ServerConfig{{Name: "lobby", Address: "127.0.0.1:1"}, {Name: "pvp", Address: "127.0.0.1:2"},
			{Name: "vip", Address: "127.0.0.1:3", Allowed: []string{ppAdmin}}}}
	for _, p := range []PluginPlayer{{XUID: ppAdmin, Name: "JAdmin"}, {XUID: ppMod, Name: "JMod"}, {XUID: ppPlayer, Name: "Steve"}} {
		p.Server, p.Plugin, p.Address = "lobby", "delta", "10.0.0.9:5000"
		if msg, refused := n.PluginLogin(p.XUID, p.Name, p.Address, p.Server, nil); refused {
			t.Fatalf("%s refused: %s", p.Name, msg)
		}
		(&Network{}).PluginPlayerJoin(p)
	}
	return n, f
}

func run(t *testing.T, n *Network, xuid, line string) (bool, string) {
	t.Helper()
	handled, lines, err := n.RunPluginCommand(xuid, line)
	if err != nil {
		t.Fatal(err)
	}
	return handled, strings.Join(lines, "\n")
}

func TestPluginPlayersInGlistAndPlayers(t *testing.T) {
	n, _ := pluginTestNetwork(t)
	handled, out := run(t, n, ppAdmin, "glist")
	if !handled || !strings.Contains(out, "(0 Bedrock, ") || !strings.Contains(out, "[lobby] (3): JAdmin, JMod, Steve") {
		t.Fatalf("%v %q", handled, out)
	}
	if p, ok := n.FindPlayer("steve"); !ok || p.Plugin != "delta" || p.Server != "lobby" {
		t.Fatalf("FindPlayer: %+v %v", p, ok)
	}
	(&Network{}).PluginPlayerSwitch(ppPlayer, "pvp")
	_, out = run(t, n, ppAdmin, "glist")
	if !strings.Contains(out, "[pvp] (1): Steve") {
		t.Fatalf("after switch: %q", out)
	}
}

func TestPluginServerCommand(t *testing.T) {
	n, f := pluginTestNetwork(t)
	handled, out := run(t, n, ppPlayer, "server")
	if !handled || !strings.Contains(out, "You are on lobby") || strings.Contains(out, "vip") {
		t.Fatalf("list: %v %q", handled, out)
	}
	if handled, _ = run(t, n, ppPlayer, "server pvp"); !handled || f.moves[ppPlayer] != "pvp" {
		t.Fatalf("move: %v %v", handled, f.moves)
	}
	if _, out = run(t, n, ppPlayer, "server vip"); f.moves[ppPlayer] != "pvp" || out == "" {
		t.Fatalf("moved to a closed server: %v %q", f.moves, out)
	}
	if handled, _ = run(t, n, ppPlayer, "server nowhere"); handled {
		t.Fatal("an unknown server was not left to the backend")
	}
}

func TestPluginCommandPermissions(t *testing.T) {
	n, f := pluginTestNetwork(t)
	// A player is not staff: /ban, /kick and /send go to their server, as a Bedrock player's do.
	for _, line := range []string{"ban JMod", "kick JMod", "send JMod pvp", "beacon close", "mute JMod 1h"} {
		if handled, out := run(t, n, ppPlayer, line); handled {
			t.Fatalf("%s handled for a player: %q", line, out)
		}
	}
	// A moderator: kick yes, but not staff, and bans only up to a day.
	if _, out := run(t, n, ppMod, "kick JAdmin"); !strings.Contains(out, "is staff") || len(f.kicks) != 0 {
		t.Fatalf("mod kicked staff: %q %v", out, f.kicks)
	}
	if handled, out := run(t, n, ppMod, "ban Steve 7d"); !handled || !strings.Contains(out, "up to 1 day") || len(f.kicks) != 0 {
		t.Fatalf("a moderator banned for longer than a day: %v %q", handled, out)
	}
	if handled, _ := run(t, n, ppMod, "send Steve pvp"); handled {
		t.Fatal("a moderator used /send")
	}
	// An admin.
	if _, out := run(t, n, ppAdmin, "send Steve pvp"); !strings.Contains(out, "Moving 1 player") {
		t.Fatalf("send: %q", out)
	}
	runBatchedWait(t, f, ppPlayer, "pvp")
	if _, out := run(t, n, ppAdmin, "kick Steve being loud"); !strings.Contains(out, "Kicked Steve") || f.kicks[ppPlayer] != "You were kicked: being loud." {
		t.Fatalf("kick: %q %v", out, f.kicks)
	}
	cmds := func(xuid string) (names []string) {
		for _, c := range n.PluginCommands(xuid) {
			if !c.Check {
				names = append(names, c.Name)
			}
		}
		return
	}
	if got := cmds(ppPlayer); !slices.Equal(got, []string{"server"}) {
		t.Fatalf("player's commands: %v", got)
	}
	if got := cmds(ppMod); !slices.Contains(got, "ban") || slices.Contains(got, "send") || slices.Contains(got, "banip") {
		t.Fatalf("moderator's commands: %v", got)
	}
	if got := cmds(ppAdmin); !slices.Contains(got, "send") || !slices.Contains(got, "banip") {
		t.Fatalf("admin's commands: %v", got)
	}
	if got := n.PluginComplete(ppPlayer, "server p"); !slices.Equal(got, []string{"pvp"}) {
		t.Fatalf("complete: %v", got)
	}
	if got := n.PluginComplete(ppPlayer, "server "); !slices.Equal(got, []string{"lobby", "pvp"}) {
		t.Fatalf("complete after a space: %v", got)
	}
	if got := n.PluginComplete(ppPlayer, "ban "); got != nil {
		t.Fatalf("completed a command the player may not use: %v", got)
	}
}

// runBatchedWait waits for Send's moves, which run in the background.
func runBatchedWait(t *testing.T, f *fakeActions, xuid, server string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		f.mu.Lock()
		got := f.moves[xuid]
		f.mu.Unlock()
		if got == server {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s not moved to %s", xuid, server)
}

func TestPluginBanAndMute(t *testing.T) {
	n, f := pluginTestNetwork(t)
	if _, out := run(t, n, ppAdmin, "mute Steve 1h spam"); !strings.Contains(out, "Muted Steve") {
		t.Fatalf("mute: %q", out)
	}
	if m := f.msgs[ppPlayer]; len(m) != 1 || !strings.Contains(m[0], "You were muted") {
		t.Fatalf("mute message: %v", m)
	}
	allow, lines, _ := n.PluginChat(ppPlayer, "hello")
	if allow || len(lines) != 1 || !strings.Contains(lines[0], "You are muted") {
		t.Fatalf("muted chat: %v %v", allow, lines)
	}
	if handled, out := run(t, n, ppPlayer, "msg JMod hi"); !handled || !strings.Contains(out, "You are muted") {
		t.Fatalf("muted /msg: %v %q", handled, out)
	}
	if allow, _, _ := n.PluginChat(ppMod, "hello"); !allow {
		t.Fatal("an unmuted player's chat was refused")
	}
	if handled, _ := run(t, n, ppMod, "msg Steve hi"); handled {
		t.Fatal("/msg of an unmuted player was not left to the server")
	}
	run(t, n, ppAdmin, "unmute Steve")
	if allow, _, _ := n.PluginChat(ppPlayer, "hello"); !allow {
		t.Fatal("still muted after /unmute")
	}

	if _, out := run(t, n, ppAdmin, "ban Steve 1d griefing"); !strings.Contains(out, "Banned Steve") {
		t.Fatalf("ban: %q", out)
	}
	if !strings.Contains(f.kicks[ppPlayer], "You are banned") || !strings.Contains(f.kicks[ppPlayer], "griefing") {
		t.Fatalf("ban kick: %v", f.kicks)
	}
	(&Network{}).PluginPlayerLeave(ppPlayer)
	msg, refused := n.PluginLogin(ppPlayer, "Steve", "10.0.0.9", "lobby", nil)
	if !refused || !strings.Contains(msg, "griefing") {
		t.Fatalf("banned login: %v %q", refused, msg)
	}
	// An admin can't be banned by another admin in game.
	if _, out := run(t, n, ppAdmin, "ban JAdmin"); !strings.Contains(out, "is an admin") {
		t.Fatalf("banned an admin: %q", out)
	}
}

func TestPluginLoginChecks(t *testing.T) {
	n, _ := pluginTestNetwork(t)
	if _, refused := n.PluginLogin(ppPlayer, "Steve", "", "vip", nil); !refused {
		t.Fatal("a player let onto a server whose allowed list leaves them out")
	}
	if _, refused := n.PluginLogin(ppAdmin, "JAdmin", "", "vip", nil); refused {
		t.Fatal("an allowed player refused")
	}
	if msg, refused := n.PluginLogin(ppPlayer, "Steve", "", "lobby", func(x string) bool { return x == ppAdmin }); !refused || msg == "" {
		t.Fatal("allowed-xuids not checked")
	}
	if _, refused := n.PluginLogin("", "Steve", "", "lobby", nil); !refused {
		t.Fatal("a login without an XUID let through")
	}
	old := ClosedFile
	ClosedFile = filepath.Join(t.TempDir(), "closed.txt")
	defer func() { _ = n.Open(); ClosedFile = old }()
	f := PluginPlayerActions.(*fakeActions)
	if _, err := n.Close("Closed for a test."); err != nil {
		t.Fatal(err)
	}
	if f.kicks[ppPlayer] != "Closed for a test." || f.kicks[ppMod] != "" {
		t.Fatalf("closing kicked %v", f.kicks)
	}
	if msg, refused := n.PluginLogin(ppPlayer, "Steve", "", "lobby", nil); !refused || msg != "Closed for a test." {
		t.Fatalf("closed network let a player in: %q", msg)
	}
	if _, refused := n.PluginLogin(ppMod, "JMod", "", "lobby", nil); refused {
		t.Fatal("closed network refused a moderator")
	}
}
