package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

// TestTestPlayers goes through beacon -offline's test command.
func TestTestPlayers(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	runningMu.Lock()
	old := running
	running = FileConfig{Servers: []bridge.ServerConfig{{Name: "lobby", Address: "127.0.0.1:1", Transport: "raknet"}}, Try: []string{"lobby"}, ForwardingSecret: []byte(strings.Repeat("s", 32))}
	runningMu.Unlock()
	processCtx, offlineMode = ctx, true
	bridge.SetSeamlessSwitches(true) // as beacon.toml has it
	startPlugins(ctx, FileConfig{PluginsDir: "none"}, slog.Default())
	defer func() {
		cancel()
		bridge.SetSeamlessSwitches(false)
		pluginManager.Wait()
		bridge.SetHooks(nil)
		processCtx, offlineMode, pluginManager, addedServers = nil, false, nil, nil
		runningMu.Lock()
		running = old
		runningMu.Unlock()
	}()
	run := func(line, want string) {
		t.Helper()
		if out := strings.Join(consoleCommand(strings.Fields(line), func() {}), "\n"); !strings.Contains(out, want) {
			t.Fatalf("%s: %q", line, out)
		}
	}
	run("test servers", "test2 is up")
	run("test join Steve test1", "Steve joined")
	run("test join steve", "on already")
	run("glist", "[test1] (1): Steve")
	run("test Steve hello", "")
	run("test Steve pick 0", "no menu is open")
	run("test Alex hello", "No test player")
	run("send Steve test2", "Moving 1")
	for end := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if p := pluginNetwork().PlayerInfos(); len(p) == 1 && p[0].Server == "test2" && p[0].Edition == "bedrock" {
			break
		} else if time.Now().After(end) {
			t.Fatalf("not moved: %+v", p)
		}
	}
	time.Sleep(time.Second) // the move's end
	if err := pluginNetwork().Connect(testXUID("Steve"), "test1"); err != nil {
		t.Fatalf("the first move never ended: %v", err)
	}
	run("test leave Steve", "")
}
