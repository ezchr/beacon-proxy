package plugins

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Permission nodes, like "queue.skip": what players may do in plugins. Admins have every one. Others
// get theirs from beacon.toml's [permissions.<group>] tables and from plugins (proxy.set_permission).

// Group is a [permissions.<group>] table. The groups "everyone" and "moderators" have their players
// without a list.
type Group struct {
	Players, Allow, Deny []string
}

// ParseGroups reads beacon.toml's [permissions].
func ParseGroups(tables map[string]any) (map[string]Group, error) {
	out := map[string]Group{}
	for name, v := range tables {
		t, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("[permissions] %s: write a [permissions.%s] table", name, name)
		}
		var g Group
		for k, v := range t {
			list, ok := v.([]any)
			into := map[string]*[]string{"players": &g.Players, "allow": &g.Allow, "deny": &g.Deny}[k]
			if into == nil {
				return nil, fmt.Errorf("[permissions.%s] %s: use players, allow and deny", name, k)
			}
			for _, x := range list {
				s, isText := x.(string)
				ok = ok && isText
				*into = append(*into, s)
			}
			if !ok {
				return nil, fmt.Errorf(`[permissions.%s] %s: write a list, like ["a", "b"]`, name, k)
			}
		}
		out[strings.ToLower(name)] = g
	}
	return out, nil
}

// SetGroups gives the manager beacon.toml's groups.
func (m *Manager) SetGroups(g map[string]Group) {
	m.permMu.Lock()
	m.groups = g
	m.permMu.Unlock()
	m.commandsChanged()
}

// Allowed reports whether a player has a permission. The most exact rule counts: "queue.skip" over
// "queue.*" over "*"; between equal ones a plugin's over beacon.toml's, then a refusal.
func (m *Manager) Allowed(xuid, role, node string) bool {
	if node == "" || role == "admin" {
		return true
	}
	node = strings.ToLower(node)
	m.permMu.Lock()
	defer m.permMu.Unlock()
	best, allowed := 0, false
	rule := func(pattern string, allow bool, from int) {
		pattern = strings.ToLower(pattern)
		exact := 0
		if pattern == node {
			exact = len(node) + 1
		} else if p, wild := strings.CutSuffix(pattern, "*"); wild && strings.HasPrefix(node, p) {
			exact = len(p)
		} else {
			return
		}
		if rank := (exact+1)*4 + from; rank > best || rank == best && !allow {
			best, allowed = rank, allow
		}
	}
	for name, g := range m.groups {
		if name != "everyone" && !(name == "moderators" && role == "moderator") && !slices.Contains(g.Players, xuid) {
			continue
		}
		for _, p := range g.Allow {
			rule(p, true, 0)
		}
		for _, p := range g.Deny {
			rule(p, false, 0)
		}
	}
	for _, set := range m.playerPerms[xuid] {
		for p, allow := range set {
			rule(p, allow, 1)
		}
	}
	return allowed
}

// setPermission sets a player's permission until they leave or the plugin stops; allow nil takes it
// back.
func (p *plugin) setPermission(xuid, node string, allow *bool) error {
	if xuid == "" || node == "" {
		return badParams(errors.New("xuid or permission is missing"))
	}
	m := p.m
	m.permMu.Lock()
	if m.playerPerms == nil {
		m.playerPerms = map[string]map[string]map[string]bool{}
	}
	if m.playerPerms[xuid] == nil {
		m.playerPerms[xuid] = map[string]map[string]bool{}
	}
	if m.playerPerms[xuid][p.name] == nil {
		m.playerPerms[xuid][p.name] = map[string]bool{}
	}
	if allow == nil {
		delete(m.playerPerms[xuid][p.name], node)
	} else {
		m.playerPerms[xuid][p.name][node] = *allow
	}
	m.permMu.Unlock()
	m.commandsChanged()
	return nil
}

// forgetPlayer drops what plugins allowed a player who is gone.
func (m *Manager) forgetPlayer(xuid string) {
	m.permMu.Lock()
	defer m.permMu.Unlock()
	delete(m.playerPerms, xuid)
}

// forgetPluginOf drops what the plugin of a connection that ended allowed.
func (m *Manager) forgetPluginOf(c *rpcConn) {
	if c.plugin == "" {
		return
	}
	name := c.plugin
	m.permMu.Lock()
	defer m.permMu.Unlock()
	for _, by := range m.playerPerms {
		delete(by, name)
	}
}
