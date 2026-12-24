package bridge

import (
	"net"
	"sync"
	"time"

	"github.com/df-mc/go-nethernet"
)

// joinHosts remembers, by the client's own NetherNet network id, the Host its POST /v1/join named,
// until the connection's login reads it.
var joinHosts struct {
	sync.Mutex
	m     map[string]joinHost
	swept time.Time
}

type joinHost struct {
	host string
	at   time.Time
}

const (
	joinHostTTL  = 2 * time.Minute
	maxJoinHost  = 255  // the longest DNS name
	maxJoinHosts = 4096 // kept at once; past it a login has no join host to compare
)

// rememberJoinHost notes the Host of a /v1/join offer from networkID.
func rememberJoinHost(networkID, host string) {
	if networkID == "" || host == "" || len(host) > maxJoinHost {
		return
	}
	joinHosts.Lock()
	defer joinHosts.Unlock()
	if joinHosts.m == nil {
		joinHosts.m = map[string]joinHost{}
	}
	t := time.Now()
	if t.Sub(joinHosts.swept) > 10*time.Second {
		joinHosts.swept = t
		for k, v := range joinHosts.m {
			if t.Sub(v.at) > joinHostTTL {
				delete(joinHosts.m, k)
			}
		}
	}
	if _, ok := joinHosts.m[networkID]; ok || len(joinHosts.m) < maxJoinHosts {
		joinHosts.m[networkID] = joinHost{host, t}
	}
}

// joinHostOf returns the Host the client of a direct-IP connection asked /v1/join for, or "".
func joinHostOf(remote net.Addr) string {
	a, ok := remote.(*nethernet.Addr)
	if !ok || a == nil {
		return ""
	}
	joinHosts.Lock()
	defer joinHosts.Unlock()
	h, ok := joinHosts.m[a.NetworkID]
	if !ok || time.Since(h.at) > joinHostTTL {
		return ""
	}
	return h.host
}
