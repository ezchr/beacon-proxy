package plugins

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func reloadManager(t *testing.T, script bool) (*Manager, string, func()) {
	t.Helper()
	dir := setupPlugin(t, "stay", `"sign-logins"`)
	if script { // a program of its own, which an update can replace
		if runtime.GOOS == "windows" {
			t.Skip("the test program is a shell script")
		}
		self, _ := os.Executable()
		os.WriteFile(filepath.Join(dir, "run.sh"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q plugin-mode=stay\n", self)), 0o755)
		os.WriteFile(filepath.Join(dir, ManifestFile), []byte("name = \"test\"\napi-version = 1\nexecutable = \"run.sh\"\npermissions = [\"sign-logins\"]\n"), 0o644)
	}
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		StopTimeout: 3 * time.Second, MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
		ReloadCheck: 1500 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	waitFor(t, filepath.Join(dir, "out.txt"), "sign ", 10*time.Second)
	return m, dir, func() { cancel(); m.Wait() }
}

func hellos(dir string) int {
	b, _ := os.ReadFile(filepath.Join(dir, "out.txt"))
	return strings.Count(string(b), "hello ok")
}

func joined(lines []string) string { return strings.Join(lines, "\n") }

// With no staged .new, a plain reload leaves the plugin running; naming it (or "plugins")
// restarts it.
func TestReloadKeepsOrRestarts(t *testing.T) {
	m, dir, stop := reloadManager(t, false)
	defer stop()
	if got := joined(m.Reload("")); !strings.Contains(got, "test: kept") {
		t.Fatalf("reload: %s", got)
	}
	if n := hellos(dir); n != 1 {
		t.Fatalf("plain reload restarted the plugin (%d runs)", n)
	}
	if got := joined(m.Reload("test")); !strings.Contains(got, "test: restarted") {
		t.Fatalf("reload test: %s", got)
	}
	if n := hellos(dir); n != 2 {
		t.Fatalf("runs after restart: %d", n)
	}
	if got := joined(m.Reload("plugins")); !strings.Contains(got, "test: restarted") {
		t.Fatalf("reload plugins: %s", got)
	}
	if got := joined(m.Reload("nope")); !strings.Contains(got, `no plugin called "nope"`) {
		t.Fatalf("reload nope: %s", got)
	}
}

// A staged run.sh.new replaces the program; the old one is kept as a backup.
func TestReloadUpdatesFromNew(t *testing.T) {
	m, dir, stop := reloadManager(t, true)
	defer stop()
	self, _ := os.Executable()
	os.WriteFile(filepath.Join(dir, "run.sh.new"), []byte(fmt.Sprintf("#!/bin/sh\necho new >> newran.txt\nexec %q plugin-mode=stay\n", self)), 0o644)
	got := joined(m.Reload(""))
	if !strings.Contains(got, "test: updated to md5 ") {
		t.Fatalf("reload: %s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "newran.txt")); err != nil {
		t.Fatal("the new program did not run")
	}
	if _, err := os.Stat(filepath.Join(dir, "run.sh.new")); err == nil {
		t.Fatal("run.sh.new is still there")
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "run.sh.bak_before_reload_*"))
	if len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	if st, _ := os.Stat(filepath.Join(dir, "run.sh")); st.Mode()&0o100 == 0 {
		t.Fatal("the new program is not executable")
	}
}

// A new program that exits at once is rolled back: the old one runs again.
func TestReloadRollsBackBadNew(t *testing.T) {
	m, dir, stop := reloadManager(t, true)
	defer stop()
	os.WriteFile(filepath.Join(dir, "run.sh.new"), []byte("#!/bin/sh\necho bad >> badran.txt\nexit 1\n"), 0o755)
	got := joined(m.Reload(""))
	if !strings.Contains(got, "test: ROLLED BACK") {
		t.Fatalf("reload: %s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "badran.txt")); err != nil {
		t.Fatal("the bad program never ran")
	}
	if _, err := os.Stat(filepath.Join(dir, "run.sh.failed")); err != nil {
		t.Fatal("the failed program was not kept as run.sh.failed")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "run.sh"))
	if !strings.Contains(string(b), "plugin-mode=stay") {
		t.Fatalf("run.sh is not the old program: %s", b)
	}
	if !m.plugins["test"].isRunning() {
		t.Fatal("the old program is not running again")
	}
}

// A reload applies what changed in beacon.toml: settings with a restart, permissions at once, and
// plugins that are disabled, new or gone.
func TestReloadAppliesConfigs(t *testing.T) {
	m, dir, stop := reloadManager(t, false)
	defer stop()
	out := filepath.Join(dir, "out.txt")
	m.SetConfigs(map[string]Config{"test": mustConfig(map[string]any{"listen": "y", "sign-logins": false})})
	if got := joined(m.Reload("")); !strings.Contains(got, "its settings changed") {
		t.Fatalf("reload: %s", got)
	}
	if hellos(dir) != 1 || m.plugins["test"].has(PermSignLogins) {
		t.Fatal("a plain reload restarted the plugin, or left it the permission")
	}
	m.Reload("test")
	waitFor(t, out, "config=map[listen:y]", 5*time.Second)
	m.SetConfigs(map[string]Config{"test": mustConfig(map[string]any{"enabled": false})})
	if got := joined(m.Reload("")); !strings.Contains(got, "test: stopped (disabled") || len(m.Names()) != 0 {
		t.Fatalf("disable: %s", got)
	}
	m.SetConfigs(nil)
	if got := joined(m.Reload("")); !strings.Contains(got, "test: started") || strings.Contains(got, "kept") {
		t.Fatalf("enable: %s", got)
	}
	waitFor(t, out, "config=map[]", 5*time.Second)
}
