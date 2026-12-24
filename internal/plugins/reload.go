package plugins

import (
	"crypto/md5"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Reload (console reload, /beacon reload, the control port's /reload): a plugin with a staged
// <executable>.new next to its program is updated: Beacon stops it, keeps the old program as
// <executable>.bak_before_reload_<time>, moves the .new in and starts it. If the new program does
// not start or exits within ReloadCheck, the old one is put back and started. Other plugins keep
// running, unless target is "plugins" (restart them all) or a plugin's name (restart that one).
// Only the restarted plugin's own players reconnect; the relay's players are not touched.
//
// Before that, SetConfigs' new settings are looked at: a plugin new in the folder or enabled again
// starts, a disabled or removed one stops, a permission taken away counts at once, and changed
// settings go to a plugin that subscribed to the config event; any other gets them when it restarts.

// ReloadMessage is what a restarted plugin's players are told before it stops.
const ReloadMessage = "§e%s is reloading: rejoin in a few seconds."

// swapReq asks a plugin's supervisor to stop the plugin, run prepare while it is stopped, and
// start it again; done gets prepare's error.
type swapReq struct {
	prepare func() error
	done    chan error
}

func (r *swapReq) run() error {
	if r.prepare == nil {
		return nil
	}
	return r.prepare()
}

// SetConfigs gives the manager beacon.toml's new [plugins] tables; Reload applies them.
func (m *Manager) SetConfigs(c map[string]Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Configs = c
}

// applyConfigs stops, starts and tells the plugins what changed in beacon.toml and the folder.
func (m *Manager) applyConfigs(target string) (out []string) {
	m.mu.Lock()
	configs := m.Configs
	list := make([]*plugin, 0, len(m.plugins))
	for _, n := range sortedKeys(m.plugins) {
		list = append(list, m.plugins[n])
	}
	m.mu.Unlock()
	for _, p := range list {
		c, ok := configs[p.name]
		if !ok {
			c = Config{Enabled: true, Settings: map[string]any{}}
		}
		why := ""
		if !c.Enabled {
			why = "disabled in beacon.toml"
		} else if _, err := os.Stat(filepath.Join(p.dir, ManifestFile)); errors.Is(err, os.ErrNotExist) {
			why = "gone from the plugins folder"
		}
		if why != "" {
			p.stop()
			<-p.done
			m.mu.Lock()
			delete(m.plugins, p.name)
			m.mu.Unlock()
			out = append(out, fmt.Sprintf("plugin %s: stopped (%s)", p.name, why))
			continue
		}
		p.mu.Lock()
		p.cfg = c
		changed := (len(c.Settings) > 0 || len(p.started.Settings) > 0) && !reflect.DeepEqual(c.Settings, p.started.Settings)
		conn := p.conn
		p.mu.Unlock()
		if !changed || strings.EqualFold(target, "plugins") || strings.EqualFold(target, p.name) {
			continue // a restart gives it them
		}
		told := false
		for _, s := range m.subscribers("config") {
			if s.c == conn && !told {
				s.c.notify("event.config", fields{"config": c.Settings})
				told = true
			}
		}
		if told {
			p.mu.Lock()
			p.started.Settings = c.Settings
			p.mu.Unlock()
			out = append(out, fmt.Sprintf("plugin %s: got its new settings", p.name))
		} else {
			out = append(out, fmt.Sprintf("plugin %s: its settings changed; \"reload %s\" restarts it with them", p.name, p.name))
		}
	}
	for _, n := range m.scan() {
		out = append(out, fmt.Sprintf("plugin %s: started", n))
	}
	return out
}

// Reload restarts or updates plugins as above and says what happened to each, one line each.
func (m *Manager) Reload(target string) []string {
	if m == nil {
		return nil
	}
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	target = strings.TrimSpace(target)
	m.mu.Lock()
	before := m.plugins
	was := make(map[string]bool, len(before))
	for n := range before {
		was[n] = true
	}
	m.mu.Unlock()
	out := m.applyConfigs(target)
	m.mu.Lock()
	names := sortedKeys(m.plugins)
	list := make([]*plugin, 0, len(names))
	for _, n := range names {
		list = append(list, m.plugins[n])
	}
	m.mu.Unlock()
	if target != "" && !strings.EqualFold(target, "plugins") {
		found := false
		for _, p := range list {
			found = found || strings.EqualFold(p.name, target)
		}
		if !found {
			return []string{fmt.Sprintf("plugins: no plugin called %q (running: %s)", target, strings.Join(names, ", "))}
		}
	}
	for _, p := range list {
		if !was[p.name] {
			continue // just started
		}
		line := m.reloadOne(p, strings.EqualFold(target, "plugins") || strings.EqualFold(target, p.name))
		m.Log.Info("plugins: reload: " + line)
		out = append(out, "plugin "+line)
	}
	return out
}

func (m *Manager) reloadOne(p *plugin, restart bool) string {
	name := p.name
	if len(p.manifest().Command) > 0 { // nothing of its own to stage: a restart runs the new files
		if !restart {
			return name + ": kept"
		}
		if err := m.restart(p, nil); err != nil {
			return fmt.Sprintf("%s: restart failed: %v", name, err)
		}
		return name + ": restarted"
	}
	exe, err := p.executable()
	if err != nil {
		return fmt.Sprintf("%s: not reloaded: %v", name, err)
	}
	staged := exe + ".new"
	if _, err := os.Stat(staged); err != nil {
		if !restart {
			return name + ": kept (no " + baseName(staged) + ")"
		}
		if err := m.restart(p, nil); err != nil {
			return fmt.Sprintf("%s: restart failed: %v", name, err)
		}
		return name + ": restarted (" + describe(exe) + ")"
	}
	newDesc := describe(staged)
	backup := exe + ".bak_before_reload_" + time.Now().UTC().Format("20060102-150405")
	err = m.restart(p, func() error {
		if err := os.Rename(exe, backup); err != nil {
			return fmt.Errorf("back up the old program: %w", err)
		}
		if err := os.Rename(staged, exe); err != nil {
			_ = os.Rename(backup, exe)
			return fmt.Errorf("move the new program in: %w", err)
		}
		return os.Chmod(exe, 0o755)
	})
	if err == nil {
		return fmt.Sprintf("%s: updated to %s; the old one is %s", name, newDesc, baseName(backup))
	}
	// Put the old program back and start it.
	failed := err
	err = m.restart(p, func() error {
		if _, err := os.Stat(backup); err != nil {
			return nil // the swap never happened: the old program is still in place
		}
		_ = os.Rename(exe, exe+".failed")
		return os.Rename(backup, exe)
	})
	if err != nil {
		return fmt.Sprintf("%s: the new build (%s) failed (%v), and so did going back to the old one: %v", name, newDesc, failed, err)
	}
	return fmt.Sprintf("%s: ROLLED BACK: the new build (%s) failed: %v; the old one runs again (the new one is %s)", name, newDesc, failed, baseName(exe)+".failed")
}

// restart tells the plugin's players, has the supervisor stop it, run prepare and start it, and
// checks the new run stays up for ReloadCheck.
func (m *Manager) restart(p *plugin, prepare func() error) error {
	check := m.ReloadCheck
	if check <= 0 {
		check = 5 * time.Second
	}
	for _, x := range m.playersOf(p.name) {
		_ = m.Message(x, fmt.Sprintf(ReloadMessage, p.name))
	}
	before := p.runs.Load()
	req := &swapReq{prepare: prepare, done: make(chan error, 1)}
	select {
	case p.ctl <- req:
	case <-time.After(m.StopTimeout + 5*time.Second):
		return errors.New("the plugin's supervisor did not answer")
	}
	if err := <-req.done; err != nil {
		return err
	}
	deadline := time.Now().Add(check)
	for time.Now().Before(deadline) {
		if p.runs.Load() > before+1 {
			return errors.New("it exited right after starting")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if p.runs.Load() != before+1 || !p.isRunning() {
		return fmt.Errorf("it did not stay up for %s", check)
	}
	return nil
}

// playersOf are the XUIDs a plugin reported.
func (m *Manager) playersOf(plugin string) []string {
	m.ownersMu.Lock()
	defer m.ownersMu.Unlock()
	var out []string
	for x, o := range m.owners {
		if o == plugin {
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// describe names a program by its md5 and, for a Go program, its commit.
func describe(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "unreadable"
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "unreadable"
	}
	s := "md5 " + hex.EncodeToString(h.Sum(nil))
	if bi, err := buildinfo.ReadFile(path); err == nil {
		for _, kv := range bi.Settings {
			if kv.Key == "vcs.revision" && len(kv.Value) >= 7 {
				s += ", commit " + kv.Value[:7]
			}
		}
	}
	return s
}

func baseName(path string) string {
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		return path[i+1:]
	}
	return path
}
