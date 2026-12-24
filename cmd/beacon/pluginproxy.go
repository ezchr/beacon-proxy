package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
)

// Plugin API 3's side of the program (plugins.ProxyHost): the network, the servers plugins add,
// the console and the players plugins bring in.

// addedServer is a server a plugin added; it lasts until the plugin removes it or Beacon stops.
type addedServer struct {
	plugin string
	server bridge.ServerConfig
}

var addedServers []addedServer // guarded by runningMu

// withAddedServers is list (beacon.toml's) with the plugins' servers after it; beacon.toml wins a
// name both have. runningMu held.
func withAddedServers(list []bridge.ServerConfig) []bridge.ServerConfig {
	out := append([]bridge.ServerConfig{}, list...)
	for _, a := range addedServers {
		if !hasServer(out, a.server.Name) {
			out = append(out, a.server)
		}
	}
	return out
}

func hasServer(list []bridge.ServerConfig, name string) bool {
	for _, s := range list {
		if strings.EqualFold(s.Name, name) {
			return true
		}
	}
	return false
}

// Network is the running network.
func (pluginHost) Network() *bridge.Network { return pluginNetwork() }

// AddServer adds a server, or replaces the one the plugin added under that name.
func (h pluginHost) AddServer(plugin string, d plugins.ServerDef) error {
	s := bridge.ServerConfig{Name: strings.TrimSpace(d.Name), Address: d.Address, Transport: strings.ToLower(d.Transport)}
	if s.Name == "" || s.Address == "" || strings.ContainsAny(s.Name, " \t\"") || strings.EqualFold(s.Name, "try") {
		return errors.New("a server needs a name without spaces, and an address")
	}
	switch s.Transport {
	case "", bridge.TransportNetherNet, "raknet", "tcp":
	default:
		return fmt.Errorf(`transport %q: use "nethernet", "raknet" or "tcp"`, d.Transport)
	}
	if s.Transport == bridge.TransportNetherNet {
		s.Transport = ""
	}
	switch strings.ToLower(d.Forwarding) {
	case "", "beacon":
	case bridge.ForwardingEndstone:
		s.Forwarding = bridge.ForwardingEndstone
	default:
		return fmt.Errorf(`forwarding %q: use "endstone", or leave it out`, d.Forwarding)
	}
	runningMu.Lock()
	defer runningMu.Unlock()
	before := addedServers
	base := make([]bridge.ServerConfig, 0, len(running.Servers))
	mine := false
	var rest []addedServer
	for _, a := range before {
		if strings.EqualFold(a.server.Name, s.Name) {
			if a.plugin != plugin {
				return fmt.Errorf("server %s is plugin %s's", s.Name, a.plugin)
			}
			mine = true
			continue
		}
		rest = append(rest, a)
	}
	for _, r := range running.Servers {
		if strings.EqualFold(r.Name, s.Name) {
			if !mine {
				return fmt.Errorf("there is a server called %s in beacon.toml", s.Name)
			}
			continue
		}
		base = append(base, r)
	}
	if err := useServers(append(base, s)); err != nil {
		return err
	}
	addedServers = append(rest, addedServer{plugin, s})
	h.log.Info("plugins: server added", "plugin", plugin, "server", s.Name, "address", s.Address)
	return nil
}

// RemoveServer removes a server the plugin added. Players on it stay until they move.
func (h pluginHost) RemoveServer(plugin, name string) error {
	runningMu.Lock()
	defer runningMu.Unlock()
	for i, a := range addedServers {
		if !strings.EqualFold(a.server.Name, name) || a.plugin != plugin {
			continue
		}
		var base []bridge.ServerConfig
		for _, r := range running.Servers {
			if !strings.EqualFold(r.Name, name) {
				base = append(base, r)
			}
		}
		if err := useServers(base); err != nil {
			return err
		}
		addedServers = append(append([]addedServer{}, addedServers[:i]...), addedServers[i+1:]...)
		h.log.Info("plugins: server removed", "plugin", plugin, "server", a.server.Name)
		return nil
	}
	return fmt.Errorf("this plugin added no server called %q", name)
}

// useServers makes list the network's servers. runningMu held.
func useServers(list []bridge.ServerConfig) error {
	n := pluginNetwork()
	if n == nil {
		return errNoNetwork
	}
	servers, err := normalizeServers(list)
	if err != nil {
		return err
	}
	if err := n.Reload(servers, running.Try, running.ForcedHosts, adminSet(running.Admins)); err != nil {
		return err
	}
	running.Servers = list
	go pluginManager.BackendsChanged() // they read the new list through running
	return nil
}

// stopBeacon ends the program as the console's end does.
var stopBeacon context.CancelFunc = func() {}

// Console runs a console command.
func (pluginHost) Console(line string) []string {
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "/"))
	if len(f) == 0 {
		return []string{}
	}
	out := consoleCommand(f, stopBeacon)
	if out == nil {
		out = []string{}
	}
	return out
}

// ServePlayer serves a player a plugin brings in.
func (h pluginHost) ServePlayer(c bridge.LocalConn) { serveLocal(processCtx, c, h.log) }

// serveLocal serves a player who came in through a plugin with the relay,
// as any other player.
func serveLocal(ctx context.Context, c bridge.LocalConn, log *slog.Logger) {
	if ctx == nil {
		ctx = context.Background()
	}
	n := pluginNetwork()
	if n == nil {
		log.Info("a player joined before the relay's network is up, refusing them")
		_ = c.Close()
		return
	}
	bridge.HandleLocal(ctx, c, bridge.Config{Network: n, AllowXUID: allowedXUIDs(), Log: log})
}

// relayless reports whether the config's mode has no relay: nothing of a player passes through
// Beacon, so there is nothing for plugins to do.
func relayless(cfg FileConfig) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.BackendTransport), bridge.TransportNetherNetNoRelay)
}
