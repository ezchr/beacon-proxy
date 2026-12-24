package plugins

import (
	"encoding/json"
	"sync/atomic"
	"testing"
)

func TestPlayerPingReachesItsConnection(t *testing.T) {
	p := &plugin{m: &Manager{}}
	ms := new(atomic.Int64)
	p.pings.Store("17", ms)
	for _, params := range []string{`{"connection":"17","ms":42}`, `{"connection":"18","ms":7}`, `{"connection":"17","ms":-1}`} {
		if _, err := p.handle(nil, "player.ping", json.RawMessage(params)); err != nil {
			t.Fatal(err)
		}
	}
	if ms.Load() != 42 {
		t.Fatalf("ping %d", ms.Load())
	}
}
