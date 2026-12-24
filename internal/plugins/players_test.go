package plugins

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
)

// playerHost is fakeHost with API 2's players and commands.
type playerHost struct {
	fakeHost
	mu     sync.Mutex
	joined map[string]JavaPlayer
	left   []string
}

func (h *playerHost) PlayerJoin(plugin string, p JavaPlayer) error {
	if p.Name == "Banned" {
		return &Refusal{Message: "You are banned from this network."}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.joined[p.XUID] = p
	return nil
}
func (h *playerHost) PlayerLeave(plugin, xuid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.joined, xuid)
	h.left = append(h.left, xuid)
}
func (h *playerHost) PlayerSwitch(plugin, xuid, server string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.joined[xuid]
	p.Server = server
	h.joined[xuid] = p
	return nil
}
func (h *playerHost) ChatCheck(plugin, xuid, message string) (ChatResult, error) {
	if message == "muted" {
		return ChatResult{Allow: false, Lines: []string{"You are muted."}}, nil
	}
	return ChatResult{Allow: true}, nil
}
func (h *playerHost) Commands(xuid string) []Command {
	out := []Command{{Name: "server"}, {Name: "glist"}}
	if xuid == "admin" {
		out = append(out, Command{Name: "ban"})
	}
	return out
}
func (h *playerHost) RunCommand(plugin, xuid, line string) (CommandResult, error) {
	if strings.HasPrefix(line, "glist") {
		return CommandResult{Handled: true, Lines: []string{"1 players online."}}, nil
	}
	return CommandResult{}, nil
}
func (h *playerHost) Complete(xuid, line string) []string { return []string{"lobby"} }

func testPlugin(perms ...string) (*plugin, *playerHost) {
	h := &playerHost{joined: map[string]JavaPlayer{}}
	m := &Manager{Host: h, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), plugins: map[string]*plugin{}}
	p := &plugin{m: m, name: "delta", man: Manifest{Name: "delta", Permissions: perms}}
	m.plugins["delta"] = p
	return p, h
}

func call(t *testing.T, p *plugin, method string, params any) (json.RawMessage, *rpcError) {
	t.Helper()
	b, _ := json.Marshal(params)
	res, err := p.handle(nil, method, b)
	if err != nil {
		var re *rpcError
		if !errors.As(err, &re) {
			re = &rpcError{Code: codeFailed, Message: err.Error()}
		}
		return nil, re
	}
	out, _ := json.Marshal(res)
	return out, nil
}

var everyV2Method = []string{"players.join", "players.leave", "players.switch", "chat.check", "commands.list", "commands.run", "commands.complete"}

func TestV2MethodsNeedTheirPermission(t *testing.T) {
	p, _ := testPlugin(PermSignLogins) // an API 1 plugin's permissions
	for _, m := range everyV2Method {
		if _, err := call(t, p, m, map[string]any{"xuid": "1", "name": "A", "server": "lobby"}); err == nil || err.Code != codeDenied {
			t.Errorf("%s without its permission: %v", m, err)
		}
	}
	// players does not give commands, nor commands players.
	p, _ = testPlugin(PermPlayers)
	if _, err := call(t, p, "commands.list", map[string]any{}); err == nil || err.Code != codeDenied {
		t.Errorf("commands.list with players only: %v", err)
	}
	p, _ = testPlugin(PermCommands)
	if _, err := call(t, p, "players.join", map[string]any{"xuid": "1", "name": "A", "server": "lobby"}); err == nil || err.Code != codeDenied {
		t.Errorf("players.join with commands only: %v", err)
	}
}

func TestOwnerTurnsPermissionsOff(t *testing.T) {
	c, err := ParseConfig(map[string]any{"players": false, "commands": false, "sign-logins": true, "listen": ":1"})
	if err != nil {
		t.Fatal(err)
	}
	p := &plugin{man: Manifest{Permissions: []string{PermSignLogins, PermPlayers, PermCommands}}, cfg: c}
	if got := p.permissions(); !slices.Equal(got, []string{PermSignLogins}) {
		t.Fatalf("granted %v", got)
	}
	for _, k := range []string{"enabled", "players", "proxy"} {
		if _, err := ParseConfig(map[string]any{k: "false"}); err == nil {
			t.Errorf(`%s = "false" (quoted) was taken without an error`, k)
		}
	}
	if _, ok := c.Settings["players"]; ok {
		t.Fatal("players = false went to the plugin's settings")
	}
}

func TestPlayersJoinSwitchLeave(t *testing.T) {
	p, h := testPlugin(PermPlayers, PermCommands)
	if _, err := call(t, p, "players.join", map[string]any{"xuid": "1", "name": "Steve", "server": "lobby"}); err != nil {
		t.Fatal(err)
	}
	if h.joined["1"].Name != "Steve" || p.m.owner("1") != p {
		t.Fatalf("not joined: %v", h.joined)
	}
	if _, err := call(t, p, "players.join", map[string]any{"xuid": "1"}); err == nil || err.Code != codeInvalidParams {
		t.Errorf("join without name: %v", err)
	}
	if _, err := call(t, p, "players.switch", map[string]any{"xuid": "1", "server": "pvp"}); err != nil || h.joined["1"].Server != "pvp" {
		t.Fatalf("switch: %v %v", err, h.joined["1"])
	}
	if _, err := call(t, p, "players.switch", map[string]any{"xuid": "2", "server": "pvp"}); err == nil {
		t.Error("switched a player the plugin never reported")
	}
	if _, err := call(t, p, "players.leave", map[string]any{"xuid": "1"}); err != nil || len(h.joined) != 0 || p.m.owner("1") != nil {
		t.Fatalf("leave: %v %v", err, h.joined)
	}
}

func TestPlayersJoinRefused(t *testing.T) {
	p, h := testPlugin(PermPlayers)
	_, err := call(t, p, "players.join", map[string]any{"xuid": "9", "name": "Banned", "server": "lobby"})
	if err == nil || err.Code != codeRefused || !strings.Contains(err.Message, "banned") {
		t.Fatalf("got %v", err)
	}
	if len(h.joined) != 0 || p.m.owner("9") != nil {
		t.Fatal("a refused player was noted")
	}
}

type refusingHost struct{ fakeHost }

func (refusingHost) Sign(string, SignRequest) (SignResult, error) {
	return SignResult{}, &Refusal{Message: "The server is closed."}
}

func TestLoginSignRefusal(t *testing.T) {
	m := &Manager{Host: refusingHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	p := &plugin{m: m, name: "delta", man: Manifest{Name: "delta", Permissions: []string{PermSignLogins}}}
	_, err := call(t, p, "login.sign", map[string]any{"backend": "lobby", "player": map[string]any{"xuid": "1"}})
	if err == nil || err.Code != codeRefused || err.Message != "The server is closed." {
		t.Fatalf("got %v", err)
	}
}

func TestChatCheck(t *testing.T) {
	p, _ := testPlugin(PermPlayers)
	if _, err := call(t, p, "chat.check", map[string]any{"xuid": "1", "message": "hi"}); err == nil {
		t.Fatal("chat.check for a player never reported")
	}
	call(t, p, "players.join", map[string]any{"xuid": "1", "name": "Steve", "server": "lobby"})
	out, err := call(t, p, "chat.check", map[string]any{"xuid": "1", "message": "muted"})
	if err != nil || string(out) != `{"allow":false,"lines":["You are muted."]}` {
		t.Fatalf("%s %v", out, err)
	}
	out, _ = call(t, p, "chat.check", map[string]any{"xuid": "1", "message": "hi"})
	if string(out) != `{"allow":true}` {
		t.Fatalf("%s", out)
	}
}

func TestCommandsListRunComplete(t *testing.T) {
	p, _ := testPlugin(PermPlayers, PermCommands)
	call(t, p, "players.join", map[string]any{"xuid": "admin", "name": "Admin", "server": "lobby"})
	out, err := call(t, p, "commands.list", map[string]any{})
	if err != nil || strings.Contains(string(out), "ban") || !strings.Contains(string(out), `"server"`) {
		t.Fatalf("everyone's: %s %v", out, err)
	}
	out, _ = call(t, p, "commands.list", map[string]any{"xuid": "admin"})
	if !strings.Contains(string(out), `"ban"`) {
		t.Fatalf("admin's: %s", out)
	}
	out, err = call(t, p, "commands.run", map[string]any{"xuid": "admin", "line": "/glist"})
	if err != nil || string(out) != `{"handled":true,"lines":["1 players online."]}` {
		t.Fatalf("run: %s %v", out, err)
	}
	out, _ = call(t, p, "commands.run", map[string]any{"xuid": "admin", "line": "/gamemode 1"})
	if string(out) != `{"handled":false}` {
		t.Fatalf("not Beacon's: %s", out)
	}
	if _, err := call(t, p, "commands.run", map[string]any{"xuid": "stranger", "line": "/glist"}); err == nil {
		t.Fatal("ran a command for a player the plugin never reported")
	}
	out, _ = call(t, p, "commands.complete", map[string]any{"xuid": "admin", "line": "/server l"})
	if string(out) != `{"suggestions":["lobby"]}` {
		t.Fatalf("complete: %s", out)
	}
}

func TestHelloListsCommandsOnlyWithPermission(t *testing.T) {
	p, _ := testPlugin(PermCommands)
	if c := p.helloResult()["commands"].([]Command); len(c) != 2 {
		t.Fatalf("got %v", c)
	}
	p, _ = testPlugin()
	if c := p.helloResult()["commands"].([]Command); c != nil {
		t.Fatalf("without commands: %v", c)
	}
}

func TestDropPlayersWhenConnectionEnds(t *testing.T) {
	p, h := testPlugin(PermPlayers)
	call(t, p, "players.join", map[string]any{"xuid": "1", "name": "A", "server": "lobby"})
	call(t, p, "players.join", map[string]any{"xuid": "2", "name": "B", "server": "lobby"})
	p.m.dropPlayers("delta")
	slices.Sort(h.left)
	if len(h.joined) != 0 || !slices.Equal(h.left, []string{"1", "2"}) {
		t.Fatalf("joined %v left %v", h.joined, h.left)
	}
}

func TestActionsGoToTheOwningPlugin(t *testing.T) {
	p, _ := testPlugin(PermPlayers)
	if err := p.m.Kick("1", "bye"); !errors.Is(err, ErrNotPluginPlayer) {
		t.Fatalf("kick of nobody: %v", err)
	}
	call(t, p, "players.join", map[string]any{"xuid": "1", "name": "A", "server": "lobby"})
	if err := p.m.Kick("1", "bye"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("kick with no connection: %v", err)
	}
	// With players taken away, Beacon does not send it actions.
	p.man.Permissions = nil
	if err := p.m.Move("1", "pvp"); !errors.Is(err, ErrNotPluginPlayer) {
		t.Fatalf("move without permission: %v", err)
	}
}

func TestActionsAreSentAsNotifications(t *testing.T) {
	p, _ := testPlugin(PermPlayers)
	call(t, p, "players.join", map[string]any{"xuid": "1", "name": "A", "server": "lobby"})
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	p.setConn(newRPCConn(a))
	r := bufio.NewReader(b)
	for _, tc := range []struct {
		do   func() error
		want string
	}{
		{func() error { return p.m.Kick("1", "bye") }, `{"jsonrpc":"2.0","method":"player.kick","params":{"reason":"bye","xuid":"1"}}`},
		{func() error { return p.m.Message("1", "§ahi") }, `{"jsonrpc":"2.0","method":"player.message","params":{"lines":["§ahi"],"xuid":"1"}}`},
		{func() error { return p.m.Move("1", "pvp") }, `{"jsonrpc":"2.0","method":"player.move","params":{"server":"pvp","xuid":"1"}}`},
	} {
		errc := make(chan error, 1)
		go func() { errc <- tc.do() }()
		line, _ := r.ReadString('\n')
		if err := <-errc; err != nil || strings.TrimSpace(line) != tc.want {
			t.Fatalf("got %s (%v), want %s", line, err, tc.want)
		}
	}
}
