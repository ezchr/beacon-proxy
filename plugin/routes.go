package plugin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// Handle answers requests to Beacon's control port under /path/, for other programs on this
// machine: Handle("stats", h) gets /stats/today. Beacon waits ten seconds for h.
func (b *Beacon) Handle(path string, h http.Handler) error {
	path = strings.Trim(path, "/")
	b.mu.Lock()
	b.routes[path] = h
	b.mu.Unlock()
	return b.do("proxy.register_route", args{"path": path}, nil)
}

type routeAnswer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *routeAnswer) Header() http.Header { return a.header }

func (a *routeAnswer) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *routeAnswer) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(p)
}

func (b *Beacon) serveRoute(params json.RawMessage) any {
	var q struct {
		Method      string `json:"method"`
		Path        string `json:"path"`
		Query       string `json:"query"`
		ContentType string `json:"content_type"`
		Body        []byte `json:"body"`
	}
	if json.Unmarshal(params, &q) != nil {
		return none{}
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(q.Path, "/"), "/")
	b.mu.Lock()
	h := b.routes[name]
	b.mu.Unlock()
	a := &routeAnswer{header: http.Header{}}
	if h == nil {
		http.Error(a, "not found", http.StatusNotFound)
	} else {
		r, err := http.NewRequestWithContext(b.Context, q.Method, (&url.URL{Path: q.Path, RawQuery: q.Query}).String(), bytes.NewReader(q.Body))
		if err != nil {
			return none{}
		}
		r.Header.Set("Content-Type", q.ContentType)
		h.ServeHTTP(a, r)
	}
	return map[string]any{"status": a.status, "content_type": a.header.Get("Content-Type"), "body": a.body.Bytes()}
}
