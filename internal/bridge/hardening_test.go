package bridge

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOfferLimit(t *testing.T) {
	var l offerLimit
	now := time.Now()
	for i := range maxOffers {
		if !l.allow("203.0.113.5:1000", now) {
			t.Fatalf("offer %d refused", i)
		}
	}
	if l.allow("203.0.113.5:1001", now) {
		t.Error("one address got past the limit")
	}
	if !l.allow("203.0.113.6:1000", now) || !l.allow("127.0.0.1:1000", now) {
		t.Error("another address, or this machine, was refused")
	}
	if !l.allow("203.0.113.5:1000", now.Add(offerWindow+time.Second)) {
		t.Error("the address stays refused")
	}
	for i := range maxOffers {
		l.allow(fmt.Sprintf("[2001:db8:1:2::%x]:1", i+1), now)
	}
	if l.allow("[2001:db8:1:2::ffff]:1", now) {
		t.Error("an IPv6 line got past the limit with another of its addresses")
	}
}

func TestPackKey(t *testing.T) {
	id := "6e327061-636b-3300-8000-000000000002"
	for key, want := range map[string]bool{
		id + "_1.0.0": true, id + "_1.2.3-beta.1": true, id: false,
		id + "_/../../x": false, id + "_..": false, id + `_1\..\x`: false, id + "_1..2": false,
	} {
		if packKeyRe.MatchString(key) != want {
			t.Errorf("%q: want %v", key, want)
		}
	}
}

func TestDamagedModerationKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "moderation.json")
	if err := os.WriteFile(p, []byte(`{"bans":{"1":{`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModStore(p)
	m.see("2", "someone", "203.0.113.5")
	if kept, _ := filepath.Glob(p + ".damaged-*"); len(kept) != 1 {
		t.Fatalf("the damaged file was not kept: %v", kept)
	}
	if again := newModStore(p); again.Seen["someone"].XUID != "2" {
		t.Error("the new file was not saved")
	}
}

type tempErr struct{ error }

func (tempErr) Timeout() bool   { return false }
func (tempErr) Temporary() bool { return true }

type flakyListener struct {
	net.Listener
	failed bool
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, tempErr{errors.New("too many open files")}
	}
	return l.Listener.Accept()
}

func TestSniffTLSTemporaryError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	door := sniffTLS(&flakyListener{Listener: ln}, nil)
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("GET"))
	got, err := door.Accept()
	if err != nil {
		t.Fatalf("the door closed: %v", err)
	}
	_ = got.Close()
}

// The limits count a "relay" outside the datacenter lists by its own address, whatever it says is related.
func TestRelayClaimNotBelieved(t *testing.T) {
	block, allow, checked := dc.block, dc.allow, dc.checked
	defer func() { dc.block, dc.allow, dc.checked = block, allow, checked }()
	_, n, _ := net.ParseCIDR("20.0.0.0/8")
	dc.block, dc.allow, dc.checked = []*net.IPNet{n}, nil, time.Now()
	for addr, want := range map[string]string{
		"1 (2) (udp4 relay 203.0.113.5:1 related 198.51.100.7:2 (resolved: 203.0.113.5:1))": "203.0.113.5",
		"1 (2) (udp4 relay 20.1.2.3:1 related 198.51.100.7:2 (resolved: 20.1.2.3:1))":       "198.51.100.7",
		"1 (2) (udp4 relay 20.1.2.3:1 related 127.0.0.1:2 (resolved: 20.1.2.3:1))":          "20.1.2.3",
	} {
		if got := pendingIP(pendingAddr(addr)); got.String() != want {
			t.Errorf("%s: counted as %v, want %s", addr, got, want)
		}
	}
}
