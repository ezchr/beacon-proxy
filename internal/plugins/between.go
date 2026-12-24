package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Between plugins: plugin.list, plugin.call, and starting one after those it depends on.

// callTimeout is how long a plugin may take to answer another.
const callTimeout = 30 * time.Second

// dependsWait is how long a plugin's start waits for the plugins it depends on.
const dependsWait = 30 * time.Second

func (p *plugin) handleBetween(c *rpcConn, method string, params json.RawMessage) (any, error) {
	if method == "plugin.ready" {
		c.ready.Store(true)
		return nil, nil
	}
	if !p.has(PermProxy) {
		return nil, &rpcError{Code: codeDenied, Message: "this plugin does not have the permission " + PermProxy}
	}
	m := p.m
	switch method {
	case "plugin.list":
		m.mu.Lock()
		defer m.mu.Unlock()
		out := []fields{}
		for _, n := range sortedKeys(m.plugins) {
			q := m.plugins[n]
			out = append(out, fields{"name": n, "version": q.manifest().Version, "running": q.isReady()})
		}
		return fields{"plugins": out}, nil
	case "plugin.call":
		var a struct {
			Plugin string          `json:"plugin"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(params, &a); err != nil {
			return nil, badParams(err)
		}
		m.mu.Lock()
		q := m.plugins[a.Plugin]
		m.mu.Unlock()
		if q == nil || q.connection() == nil {
			return nil, &rpcError{Code: codeFailed, Message: fmt.Sprintf("plugin %q is not running", a.Plugin)}
		}
		b, err := q.connection().ask("event.plugin_call", fields{"from": p.name, "method": a.Method, "params": a.Params}, callTimeout)
		if err != nil {
			return nil, err
		}
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
		}
		_ = json.Unmarshal(b, &r)
		if r.Error != "" {
			return nil, &rpcError{Code: codeFailed, Message: r.Error}
		}
		return fields{"result": r.Result}, nil
	}
	return nil, &rpcError{Code: codeNoMethod, Message: "no method " + method}
}

func (p *plugin) connection() *rpcConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conn
}

// isReady reports whether the plugin is set up. One that never says so (plugin.ready) is taken to be
// a moment after it connected.
func (p *plugin) isReady() bool {
	c := p.connection()
	return c != nil && (c.ready.Load() || time.Since(c.since) > 3*time.Second)
}

// waitDepends waits until the plugins this one depends on are ready.
func (p *plugin) waitDepends(ctx context.Context) {
	need := p.manifest().Depends
	end := time.Now().Add(dependsWait)
	for {
		need = slices.DeleteFunc(slices.Clone(need), func(n string) bool {
			p.m.mu.Lock()
			q := p.m.plugins[n]
			p.m.mu.Unlock()
			return q != nil && q.isReady()
		})
		if len(need) == 0 {
			return
		}
		if time.Now().After(end) {
			p.log().Warn("plugins: starting without a plugin it depends on", "missing", strings.Join(need, ", "), "waited", dependsWait)
			return
		}
		select {
		case <-ctx.Done():
			return
		case req := <-p.ctl:
			req.done <- req.run()
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// missing is the first plugin man depends on that is not in names.
func missing(man Manifest, names map[string]bool) error {
	for _, d := range man.Depends {
		if !names[d] {
			return errors.New("it needs the plugin " + d)
		}
	}
	return nil
}
