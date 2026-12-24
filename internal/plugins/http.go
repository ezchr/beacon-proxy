package plugins

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Plugin API 3, routes: a plugin answers requests to Beacon's control port under a path of its own
// (proxy.register_route), for other programs on this machine.

type route struct {
	c    *rpcConn
	p    *plugin
	path string // with slashes around it
}

const (
	routeTimeout = 10 * time.Second
	maxRouteBody = 1 << 20
)

func (p *plugin) registerRoute(c *rpcConn, path string) error {
	path = strings.Trim(path, "/")
	if path == "" || strings.Contains(path, "/") {
		return badParams(errors.New(`path: one word, like "stats" for /stats/...`))
	}
	path = "/" + path + "/"
	m := p.m
	m.routesMu.Lock()
	defer m.routesMu.Unlock()
	for _, r := range m.routes {
		if r.path == path && r.p != p {
			return &rpcError{Code: codeFailed, Message: path + " is already plugin " + r.p.name + "'s"}
		}
	}
	m.routes = slices.DeleteFunc(m.routes, func(r route) bool { return r.path == path })
	m.routes = append(m.routes, route{c, p, path})
	return nil
}

func (m *Manager) dropRoutes(c *rpcConn) {
	m.routesMu.Lock()
	defer m.routesMu.Unlock()
	m.routes = slices.DeleteFunc(m.routes, func(r route) bool { return r.c == c })
}

// ServeRoute answers a control port request that is a plugin's; false: it is none's.
func (m *Manager) ServeRoute(w http.ResponseWriter, r *http.Request) bool {
	m.routesMu.Lock()
	i := slices.IndexFunc(m.routes, func(o route) bool { return strings.HasPrefix(r.URL.Path, o.path) })
	if i < 0 {
		m.routesMu.Unlock()
		return false
	}
	to := m.routes[i]
	m.routesMu.Unlock()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRouteBody))
	if err != nil {
		http.Error(w, "the request is too big", http.StatusRequestEntityTooLarge)
		return true
	}
	b, err := to.c.ask("event.http", fields{"method": r.Method, "path": r.URL.Path, "query": r.URL.RawQuery,
		"content_type": r.Header.Get("Content-Type"), "body": body}, routeTimeout)
	var a struct {
		Status      int    `json:"status"`
		ContentType string `json:"content_type"`
		Body        []byte `json:"body"`
	}
	if err == nil {
		err = json.Unmarshal(b, &a)
	}
	if err != nil {
		to.p.log().Warn("plugins: no answer to a control port request", "path", r.URL.Path, "err", err)
		http.Error(w, "the plugin did not answer", http.StatusBadGateway)
		return true
	}
	if a.ContentType != "" {
		w.Header().Set("Content-Type", a.ContentType)
	}
	if a.Status == 0 {
		a.Status = http.StatusOK
	}
	w.WriteHeader(a.Status)
	_, _ = w.Write(a.Body)
	return true
}
