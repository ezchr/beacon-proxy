package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// plugin is one plugin and its supervision.
type plugin struct {
	m    *Manager
	name string
	dir  string
	stop context.CancelFunc
	done chan struct{} // closed once the supervisor has ended

	// packetsOff is until when (unix ns) it is not asked about packets (events.go).
	packetsOff atomic.Int64

	// pings are its player.open connections' round trips in ms (*atomic.Int64), by connection.
	pings sync.Map
	// incoming are players of other versions it has yet to take (chan acceptedConn), by id
	// (versions.go).
	incoming sync.Map
	origins  sync.Map // *bridge.Origin of those being served, by the same id

	running atomic.Bool
	runs    atomic.Int64  // runs started, for reload's check that the new run stayed up
	ctl     chan *swapReq // reload: stop, run prepare, start again (reload.go)
	mu      sync.Mutex
	man     Manifest
	cfg     Config
	started Config   // what the current run was given
	conn    *rpcConn // the authenticated connection of the current run, nil before hello
	takes   *rpcConn // the connection that asked for other versions' players
}

func (p *plugin) manifest() Manifest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.man
}

// has reports whether the plugin has a permission now.
func (p *plugin) has(perm string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.man.Permissions, perm) && !slices.Contains(p.cfg.Deny, perm)
}

func (p *plugin) permissions() []string {
	out := []string{}
	for _, perm := range Permissions {
		if p.has(perm) {
			out = append(out, perm)
		}
	}
	return out
}

func (p *plugin) log() *slog.Logger { return p.m.Log.With("plugin", p.name) }

func (p *plugin) isRunning() bool { return p.running.Load() }

// supervise runs the plugin until ctx is done, starting it again after it exits.
func (p *plugin) supervise(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			p.log().Error("plugins: supervisor panicked; the plugin is off until Beacon restarts", "panic", r)
		}
	}()
	p.waitDepends(ctx)
	backoff := p.m.MinBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err, req := p.runOnce(ctx)
		if ctx.Err() != nil {
			if req != nil {
				req.done <- ctx.Err()
			}
			return
		}
		if req != nil {
			req.done <- req.run()
			backoff = p.m.MinBackoff
			continue
		}
		if time.Since(started) > p.m.MaxBackoff {
			backoff = p.m.MinBackoff // it ran a good while: this is a fresh crash, not a loop
		}
		p.log().Warn("plugins: plugin exited, starting it again", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		case req := <-p.ctl: // a reload while it waits to start again: start now
			req.done <- req.run()
			backoff = p.m.MinBackoff
			continue
		}
		backoff = min(backoff*2, p.m.MaxBackoff)
	}
}

// runOnce starts the plugin, serves its connection and waits for it to exit (or stops it when
// ctx is done, or a reload asks: then it returns the reload's request).
func (p *plugin) runOnce(ctx context.Context) (error, *swapReq) {
	if man, err := ReadManifest(p.dir); err != nil {
		return err, nil
	} else if man.Name == p.name { // it may have changed with an update
		p.mu.Lock()
		p.man = man
		p.mu.Unlock()
	}
	exe, args, err := p.command()
	if err != nil {
		return err, nil
	}
	p.mu.Lock()
	p.started = p.cfg
	p.mu.Unlock()
	secret, err := newSecret()
	if err != nil {
		return err, nil
	}
	ln, err := listenLoopback()
	if err != nil {
		return fmt.Errorf("plugin port: %w", err), nil
	}
	defer ln.Close()

	dataDir := filepath.Join(p.dir, "data")
	_ = os.MkdirAll(dataDir, 0o700)
	cmd := exec.Command(exe, args...)
	cmd.Dir = p.dir
	cmd.Env = append(pluginEnv(),
		"BEACON_PLUGIN_ADDR="+ln.Addr().String(),
		"BEACON_PLUGIN_SECRET="+secret,
		"BEACON_PLUGIN_NAME="+p.name,
		fmt.Sprintf("BEACON_PLUGIN_API=%d", APIVersion),
		"BEACON_PLUGIN_DATA="+dataDir,
	)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	setProcAttr(cmd)

	// The thread that starts the child stays locked until it exits: on Linux the child gets
	// SIGKILL when that thread ends (Pdeathsig), so a plugin never outlives a Beacon killed with
	// no chance to stop it.
	exited := make(chan error, 1)
	startErr := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			startErr <- err
			return
		}
		startErr <- nil
		exited <- cmd.Wait()
	}()
	if err := <-startErr; err != nil {
		return fmt.Errorf("start %s: %w", exe, err), nil
	}
	p.running.Store(true)
	p.runs.Add(1)
	defer p.running.Store(false)
	p.log().Info("plugins: running", "version", p.manifest().Version, "pid", cmd.Process.Pid, "permissions", p.permissions())
	go p.pipeLog(stdout, slog.LevelInfo)
	go p.pipeLog(stderr, slog.LevelWarn)

	// The connections outlive ctx: the plugin is still told to stop, and may answer and log.
	connCtx, cancelConns := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelConns()
	go p.accept(connCtx, ln, secret)

	var req *swapReq
	select {
	case err := <-exited:
		p.setConn(nil)
		return exitErr(err), nil
	case <-ctx.Done():
	case req = <-p.ctl:
	}
	// Beacon is stopping, or a reload restarts the plugin: ask, then insist.
	reason := "stop"
	if req != nil {
		reason = "reload"
	}
	p.notify("shutdown", map[string]any{"reason": reason})
	interrupt(cmd)
	select {
	case err := <-exited:
		p.setConn(nil)
		if err != nil {
			p.log().Info("plugins: stopped", "exit", err, "reason", reason)
		} else {
			p.log().Info("plugins: stopped", "reason", reason)
		}
		return nil, req
	case <-time.After(p.m.StopTimeout):
	}
	p.log().Warn("plugins: did not stop in time, killed")
	kill(cmd)
	<-exited
	p.setConn(nil)
	return nil, req
}

func exitErr(err error) error {
	if err == nil {
		return errors.New("exited")
	}
	return err
}

// command is the program to run and its arguments: the manifest's command, or its executable.
func (p *plugin) command() (string, []string, error) {
	man := p.manifest()
	if len(man.Command) == 0 {
		exe, err := p.executable()
		return exe, man.Args, err
	}
	exe, err := exec.LookPath(man.Command[0])
	if err != nil {
		return "", nil, fmt.Errorf("command: %w", err)
	}
	return exe, append(slices.Clone(man.Command[1:]), man.Args...), nil
}

// executable is the manifest's executable, inside the plugin's folder.
func (p *plugin) executable() (string, error) {
	man := p.manifest()
	rel := filepath.FromSlash(man.Executable)
	if filepath.IsAbs(rel) || strings.HasPrefix(filepath.Clean(rel), "..") {
		return "", fmt.Errorf("executable %q must be inside the plugin's folder", man.Executable)
	}
	exe, err := filepath.Abs(filepath.Join(p.dir, rel))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(exe); err != nil && runtime.GOOS == "windows" {
		if _, err2 := os.Stat(exe + ".exe"); err2 == nil {
			return exe + ".exe", nil
		}
	}
	if _, err := os.Stat(exe); err != nil {
		return "", err
	}
	return exe, nil
}

// pluginEnv is Beacon's environment without its secrets.
func pluginEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "BEACON_FORWARDING_SECRET" || strings.HasPrefix(k, "BEACON_PLUGIN_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// pipeLog puts a plugin's own output lines into Beacon's log.
func (p *plugin) pipeLog(r io.Reader, level slog.Level) {
	if r == nil {
		return
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if line := strings.TrimRight(sc.Text(), "\r"); line != "" {
			p.log().Log(context.Background(), level, line, "from", "output")
		}
	}
}

// accept takes the plugin's connections: each must say hello with the run's secret first.
func (p *plugin) accept(ctx context.Context, ln net.Listener, secret string) {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go p.serveConn(ctx, c, secret)
	}
}

func (p *plugin) setConn(c *rpcConn) {
	p.mu.Lock()
	old := p.conn
	p.conn = c
	p.mu.Unlock()
	if old != nil && old != c {
		old.close()
	}
}

func (p *plugin) notify(method string, params any) {
	p.mu.Lock()
	c := p.conn
	p.mu.Unlock()
	if c != nil {
		c.notify(method, params)
	}
}

// pluginLog writes one log line a plugin sent with the log method.
func (p *plugin) pluginLog(level, msg string, attrs map[string]any) {
	l := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn", "warning":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	}
	args := make([]any, 0, 2*len(attrs))
	for _, k := range sortedKeys(attrs) {
		args = append(args, k, attrs[k])
	}
	p.log().Log(context.Background(), l, msg, args...)
}

// handle answers one request of an authenticated plugin.
func (p *plugin) handle(c *rpcConn, method string, params json.RawMessage) (any, error) {
	h := p.m.Host
	if method == "events.subscribe" || strings.HasPrefix(method, "proxy.") {
		return p.handleProxy(c, method, params)
	}
	if strings.HasPrefix(method, "plugin.") {
		return p.handleBetween(c, method, params)
	}
	switch method {
	case "versions.take":
		if !p.has(PermSignLogins) {
			return nil, &rpcError{Code: codeDenied, Message: "this plugin may not log players in (permission " + PermSignLogins + ")"}
		}
		p.mu.Lock()
		p.takes = c
		p.mu.Unlock()
		return map[string]any{}, nil
	case "backends.list":
		return map[string]any{"backends": h.Backends()}, nil
	case "login.sign":
		if !p.has(PermSignLogins) {
			return nil, &rpcError{Code: codeDenied, Message: "this plugin may not sign logins (permission sign-logins)"}
		}
		var req SignRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
		}
		res, err := h.Sign(p.name, req)
		var r *Refusal
		if errors.As(err, &r) {
			return nil, &rpcError{Code: codeRefused, Message: r.Message}
		}
		return res, err
	case "player.ping":
		var a struct {
			Connection string `json:"connection"`
			MS         int64  `json:"ms"`
		}
		if err := json.Unmarshal(params, &a); err != nil {
			return nil, badParams(err)
		}
		if v, ok := p.pings.Load(a.Connection); ok && a.MS >= 0 { // else they have left
			v.(*atomic.Int64).Store(a.MS)
		}
		return nil, nil
	case "log":
		var l struct {
			Level string         `json:"level"`
			Msg   string         `json:"msg"`
			Attrs map[string]any `json:"attrs"`
		}
		if err := json.Unmarshal(params, &l); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
		}
		p.pluginLog(l.Level, l.Msg, l.Attrs)
		return nil, nil
	case "players.join", "players.leave", "players.switch", "chat.check":
		if !p.has(PermPlayers) {
			return nil, &rpcError{Code: codeDenied, Message: "this plugin may not report players (permission players)"}
		}
		return p.handlePlayers(method, params)
	case "commands.list", "commands.run", "commands.complete":
		if !p.has(PermCommands) {
			return nil, &rpcError{Code: codeDenied, Message: "this plugin may not run Beacon's commands (permission commands)"}
		}
		return p.handleCommands(method, params)
	case "packs.list":
		packs, err := h.Packs()
		if errors.Is(err, ErrUnsupported) {
			return nil, &rpcError{Code: codeUnsupported, Message: err.Error()}
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"packs": packs}, nil
	}
	return nil, &rpcError{Code: codeNoMethod, Message: "no method " + method}
}

// helloResult is what a plugin gets for its hello.
func (p *plugin) helloResult() map[string]any {
	p.mu.Lock()
	version, settings := p.man.Version, p.started.Settings
	p.mu.Unlock()
	return map[string]any{
		"api_version":    APIVersion,
		"beacon_version": p.m.Host.Version(),
		"name":           p.name,
		"version":        version,
		"config":         settings,
		"permissions":    p.permissions(),
		"backends":       p.m.Host.Backends(),
		"commands":       p.helloCommands(),
	}
}
