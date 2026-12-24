package bridge

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"strings"
)

// Players a plugin (player.open) brings in: each one's Bedrock
// side is a LocalConn that the relay serves as it serves a Bedrock player's, through handleNetwork,
// as Geyser's players are Velocity's. The differences, all keyed on the kind of connection and
// never on an address:
//
//   - the login is an offline one, trusted without Xbox Live (proxy.InProcess);
//   - no Bedrock client checks: world nonce and library login are for Bedrock clients, and a
//     translated player is none;
//   - no datacenter verdict, login rate limit or sessions per IP: the plugin is the door;
//   - servers that speak Java themselves (java-native) are never joined this way: a move there
//     is a Java transfer to the server's java-address;
//   - behind a Java proxy (Velocity forwarding, LocalPlayer.JavaProxied) the proxy answers
//     /server, /send and /glist itself and checks bans and mutes (it can ask Beacon's control
//     API), so the relay neither takes nor lists those commands and skips the ban and mute checks.
//     The closed network and the servers' allowed lists still apply.

// HandleLocal serves Beacon's end of a local player's connection until it ends. A panic ends only
// this player.
func HandleLocal(ctx context.Context, c LocalConn, cfg Config) {
	guardInProcess(c, cfg.Log, func() {
		if cfg.Network == nil {
			_ = c.Close()
			return
		}
		cfg.World = "Java"
		if p := c.LocalPlayer(); p != nil {
			if p.Server != "" {
				cfg.FirstServer, cfg.FirstServerFunc, cfg.OnlyAllowedFunc = p.Server, nil, nil
			}
			if p.Edition != "" && p.Edition != "java" {
				cfg.World = p.Edition
			}
		}
		cfg.WorldPlayers, cfg.CheckNonce, cfg.DirectIP = nil, nil, false
		handleNetwork(ctx, c, true, cfg) // true: a player-facing connection (login, version translation)
	})
}

// guardInProcess runs serve; a panic in it is logged and closes only this player's connection.
func guardInProcess(c io.Closer, log *slog.Logger, serve func()) {
	defer func() {
		if r := recover(); r != nil {
			if log == nil {
				log = slog.Default()
			}
			log.Error("network: local player panicked, disconnecting them", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			_ = c.Close()
		}
	}()
	serve()
}

// javaPlayerOf is who a LocalConn is for, nil for other connections.
func javaPlayerOf(conn any) *LocalPlayer {
	if c, ok := conn.(LocalConn); ok {
		if p := c.LocalPlayer(); p != nil {
			return p
		}
		return &LocalPlayer{}
	}
	return nil
}

// javaProxied reports whether a Java proxy is in front of this session's player.
func (s *switchSession) javaProxied() bool { return s.java != nil && s.java.JavaProxied }

// proxyCommands are the commands a Java proxy answers itself.
var proxyCommands = map[string]bool{"server": true, "send": true, "glist": true}

// leftToProxy reports whether a command line is the Java proxy's (see javaProxied).
func (s *switchSession) leftToProxy(line string) bool {
	if !s.javaProxied() {
		return false
	}
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "/"))
	return len(f) > 0 && proxyCommands[strings.ToLower(f[0])]
}

// javaMove moves an in-process player to a java-native server; handled false for other servers.
func (s *switchSession) javaMove(server ServerConfig) (bool, error) {
	if s.java == nil || !server.JavaNative {
		return false, nil
	}
	if server.JavaAddress == "" || s.java.JavaTransfer == nil {
		return true, fmt.Errorf("%s is not open to Java players here", server.Name)
	}
	s.log.Info("network: Java transfer to a java-native server", "server", server.Name, "address", server.JavaAddress)
	return true, s.java.JavaTransfer(server.JavaAddress)
}

// withoutJavaNative leaves java-native servers out of an in-process player's join order, but for the
// one they were brought in for (Delta names one only when its servers setting does).
func withoutJavaNative(order []ServerConfig, asked string) []ServerConfig {
	out := order[:0:0]
	for _, s := range order {
		if !s.JavaNative || strings.EqualFold(s.Name, asked) {
			out = append(out, s)
		}
	}
	return out
}
