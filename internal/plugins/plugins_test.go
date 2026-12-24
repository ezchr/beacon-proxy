package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary doubles as a plugin: started with plugin-mode=<mode> it runs helperPlugin.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "plugin-mode=") {
		helperPlugin(strings.TrimPrefix(os.Args[1], "plugin-mode="))
		return
	}
	os.Exit(m.Run())
}

// helperPlugin connects, says hello and does what mode says, writing what it saw to out.txt in
// its folder.
func helperPlugin(mode string) {
	out, _ := os.OpenFile("out.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	defer out.Close()
	say := func(f string, a ...any) { fmt.Fprintf(out, f+"\n", a...) }
	c, err := net.Dial("tcp", os.Getenv("BEACON_PLUGIN_ADDR"))
	if err != nil {
		say("dial: %v", err)
		os.Exit(2)
	}
	r := bufio.NewReader(c)
	call := func(id int, method string, params any) map[string]any {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		c.Write(append(b, '\n'))
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return map[string]any{"eof": err.Error()}
			}
			var m map[string]any
			json.Unmarshal(line, &m)
			if m["id"] != nil {
				return m
			}
			say("notification %s", m["method"])
		}
	}
	secret := os.Getenv("BEACON_PLUGIN_SECRET")
	if mode == "badsecret" {
		secret = "nope"
	}
	h := call(1, "hello", map[string]any{"secret": secret, "api_version": 1, "version": "t"})
	if h["error"] != nil {
		say("hello error %v", h["error"].(map[string]any)["message"])
		os.Exit(3)
	}
	res := h["result"].(map[string]any)
	say("hello ok api=%v config=%v forwarding_secret_env=%q", res["api_version"], res["config"], os.Getenv("BEACON_FORWARDING_SECRET"))
	b := call(2, "backends.list", map[string]any{})
	list, _ := json.Marshal(b["result"])
	say("backends %s", list)
	s := call(3, "login.sign", map[string]any{"backend": "lobby", "player": map[string]any{"xuid": "1", "name": "A"}})
	if s["error"] != nil {
		say("sign error %v", s["error"].(map[string]any)["message"])
	} else {
		sr, _ := json.Marshal(s["result"])
		say("sign %s", sr)
	}
	call(4, "log", map[string]any{"level": "warn", "msg": "hello from the plugin", "attrs": map[string]any{"k": "v"}})
	switch mode {
	case "crash":
		say("crashing")
		os.Exit(1)
	case "stay":
		// Wait for notifications until Beacon stops us.
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				say("eof")
				return
			}
			var m map[string]any
			json.Unmarshal(line, &m)
			say("notification %s", m["method"])
			if m["method"] == "shutdown" {
				return
			}
		}
	}
}

type fakeHost struct{}

func (fakeHost) Backends() []Backend {
	return []Backend{{Name: "lobby", Address: "http://127.0.0.1:1", Transport: "nethernet", Forwarding: "endstone"}}
}
func (fakeHost) Sign(plugin string, req SignRequest) (SignResult, error) {
	return SignResult{Forwarding: "endstone", Token: "signed-for-" + plugin + "-" + req.Player.Name}, nil
}
func (fakeHost) Packs() ([]Pack, error) { return nil, ErrUnsupported }
func (fakeHost) Version() string        { return "test" }

// logBuf is a slog handler writing into a buffer, for checking Beacon's log.
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func setupPlugin(t *testing.T, mode string, perms string) (dir string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "test")
	os.MkdirAll(dir, 0o755)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The test binary itself, in plugin mode.
	os.WriteFile(filepath.Join(dir, ManifestFile), []byte(fmt.Sprintf(
		"name = \"test\"\nversion = \"1.0\"\napi-version = 1\ncommand = [%q, %q]\npermissions = [%s]\n", self, "plugin-mode="+mode, perms)), 0o644)
	return dir
}

func waitFor(t *testing.T, file, text string, d time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(file)
		if strings.Contains(string(b), text) {
			return string(b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := os.ReadFile(file)
	t.Fatalf("%q not in %s within %s:\n%s", text, file, d, b)
	return ""
}

func TestPluginHelloCallsAndShutdown(t *testing.T) {
	t.Setenv("BEACON_FORWARDING_SECRET", "must-not-leak")
	dir := setupPlugin(t, "stay", `"sign-logins"`)
	logs := &logBuf{}
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(logs, nil)),
		Configs: map[string]Config{"test": mustConfig(map[string]any{"listen": "x"})}, StopTimeout: 3 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	out := filepath.Join(dir, "out.txt")
	got := waitFor(t, out, "sign ", 10*time.Second)
	if !strings.Contains(got, `hello ok api=1 config=map[listen:x] forwarding_secret_env=""`) {
		t.Errorf("hello: %s", got)
	}
	if !strings.Contains(got, `"name":"lobby"`) || !strings.Contains(got, `"forwarding":"endstone"`) {
		t.Errorf("backends: %s", got)
	}
	if !strings.Contains(got, `"token":"signed-for-test-A"`) {
		t.Errorf("sign: %s", got)
	}
	m.BackendsChanged()
	waitFor(t, out, "notification backends.changed", 5*time.Second)
	cancel()
	done := make(chan struct{})
	go func() { m.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin did not stop")
	}
	waitFor(t, out, "notification shutdown", time.Second) // it was asked, not just cut off
	if !strings.Contains(logs.String(), "hello from the plugin") || !strings.Contains(logs.String(), "k=v") {
		t.Errorf("plugin log line not in Beacon's log:\n%s", logs)
	}
}

func TestPluginWithoutPermissionCannotSign(t *testing.T) {
	dir := setupPlugin(t, "stay", "")
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), StopTimeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); m.Wait() }()
	m.Start(ctx)
	got := waitFor(t, filepath.Join(dir, "out.txt"), "sign ", 10*time.Second)
	if !strings.Contains(got, "sign error this plugin may not sign logins") {
		t.Errorf("got %s", got)
	}
}

func TestOwnerCanDenySigning(t *testing.T) {
	dir := setupPlugin(t, "stay", `"sign-logins"`)
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), StopTimeout: time.Second,
		Configs: map[string]Config{"test": mustConfig(map[string]any{"sign-logins": false})}}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); m.Wait() }()
	m.Start(ctx)
	got := waitFor(t, filepath.Join(dir, "out.txt"), "sign ", 10*time.Second)
	if !strings.Contains(got, "sign error") {
		t.Errorf("got %s", got)
	}
}

func TestWrongSecretRefused(t *testing.T) {
	dir := setupPlugin(t, "badsecret", `"sign-logins"`)
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), StopTimeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); m.Wait() }()
	m.Start(ctx)
	waitFor(t, filepath.Join(dir, "out.txt"), "hello error wrong secret", 10*time.Second)
}

func TestCrashedPluginRestarts(t *testing.T) {
	dir := setupPlugin(t, "crash", `"sign-logins"`)
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		StopTimeout: time.Second, MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); m.Wait() }()
	m.Start(ctx)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(filepath.Join(dir, "out.txt"))
		if strings.Count(string(b), "crashing") >= 3 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("plugin was not restarted after crashing")
}

func TestDisabledPluginDoesNotRun(t *testing.T) {
	dir := setupPlugin(t, "stay", "")
	m := &Manager{Dir: filepath.Dir(dir), Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Configs: map[string]Config{"test": mustConfig(map[string]any{"enabled": false})}}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	time.Sleep(300 * time.Millisecond)
	cancel()
	m.Wait()
	if _, err := os.Stat(filepath.Join(dir, "out.txt")); err == nil {
		t.Fatal("disabled plugin ran")
	}
}

func TestManifestChecks(t *testing.T) {
	cases := map[string]string{
		"no name":    "version=\"1\"\napi-version=1\nexecutable=\"x\"\n",
		"bad name":   "name=\"a/b\"\napi-version=1\nexecutable=\"x\"\n",
		"no exe":     "name=\"a\"\napi-version=1\n",
		"future api": "name=\"a\"\napi-version=99\nexecutable=\"x\"\n",
		"no api":     "name=\"a\"\nexecutable=\"x\"\n",
	}
	for name, body := range cases {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, ManifestFile), []byte(body), 0o644)
		if _, err := ReadManifest(dir); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ManifestFile), []byte("name=\"delta\"\nversion=\"1\"\napi-version=1\nexecutable=\"bin/delta\"\npermissions=[\"sign-logins\"]\n"), 0o644)
	m, err := ReadManifest(dir)
	if err != nil || m.Name != "delta" || m.Permissions[0] != PermSignLogins {
		t.Fatalf("%+v %v", m, err)
	}
	p := &plugin{man: Manifest{Executable: "../escape"}, dir: dir}
	if _, err := p.executable(); err == nil {
		t.Error("an executable outside the plugin's folder was accepted")
	}
}

func mustConfig(t map[string]any) Config {
	c, err := ParseConfig(t)
	if err != nil {
		panic(err)
	}
	return c
}
