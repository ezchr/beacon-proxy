package plugins

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDependsStartInOrder(t *testing.T) {
	root := t.TempDir()
	self, _ := os.Executable()
	for name, depends := range map[string]string{"a": `"b"`, "b": "", "c": `"gone"`} {
		_ = os.MkdirAll(filepath.Join(root, name), 0o755)
		m := fmt.Sprintf("name = %q\napi-version = 1\ncommand = [%q, \"plugin-mode=stay\"]\ndepends = [%s]\n", name, self, depends)
		if err := os.WriteFile(filepath.Join(root, name, ManifestFile), []byte(m), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out logBuf
	m := &Manager{Dir: root, Host: fakeHost{}, Log: slog.New(slog.NewTextHandler(&out, nil)), StopTimeout: 3 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	defer func() { cancel(); m.Wait() }()
	a, b := `msg="plugins: running" plugin=a`, `msg="plugins: connected" plugin=b`
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && !strings.Contains(out.String(), a); time.Sleep(50 * time.Millisecond) {
	}
	log := out.String()
	if i, j := strings.Index(log, b), strings.Index(log, a); i < 0 || j < i {
		t.Fatalf("a did not start after b was there:\n%s", log)
	}
	if !strings.Contains(log, "it needs the plugin gone") || strings.Contains(log, `running" plugin=c`) {
		t.Fatalf("c started without the plugin it needs:\n%s", log)
	}
}

func TestAllowed(t *testing.T) {
	groups, err := ParseGroups(map[string]any{
		"everyone":   map[string]any{"allow": []any{"hub.*"}, "deny": []any{"hub.fly"}},
		"moderators": map[string]any{"allow": []any{"mod.*"}},
		"VIP":        map[string]any{"players": []any{"1"}, "allow": []any{"hub.fly.*", "queue.skip"}},
		"muted":      map[string]any{"players": []any{"1"}, "deny": []any{"queue.skip"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{}
	m.refreshing.Store(true) // no network to refresh
	m.SetGroups(groups)
	p := &plugin{m: m, name: "x"}
	yes, no := true, false
	_ = p.setPermission("2", "queue.*", &yes)
	_ = p.setPermission("2", "queue.vip", &no)
	for _, c := range []struct {
		xuid, role, node string
		want             bool
	}{
		{"3", "", "hub.use", true}, {"3", "", "HUB.Use", true}, {"3", "", "hub.fly", false}, {"3", "admin", "hub.fly", true}, {"3", "", "other", false},
		{"3", "", "mod.kick", false}, {"3", "moderator", "mod.kick", true}, {"1", "", "hub.fly.high", true}, {"3", "", "hub.fly.high", true},
		{"1", "", "queue.skip", false}, {"2", "", "queue.skip", true}, {"2", "", "queue.vip", false}, {"3", "", "", true},
	} {
		if got := m.Allowed(c.xuid, c.role, c.node); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	m.forgetPlayer("2")
	if m.Allowed("2", "", "queue.skip") {
		t.Error("a permission outlived the player's visit")
	}
	for _, bad := range []map[string]any{{"vip": "x"}, {"vip": map[string]any{"allow": "x"}}, {"vip": map[string]any{"nodes": []any{}}}, {"vip": map[string]any{"allow": []any{1}}}} {
		if _, err := ParseGroups(bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}
