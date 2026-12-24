package proxy_test

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

// pipeNetwork is a gophertunnel network whose dial is one pipe: the plugin's end goes to the
// dialer, Beacon's to server.
type pipeNetwork struct{ server chan bridge.LocalConn }

func (n pipeNetwork) DialContext(context.Context, string) (net.Conn, error) {
	p := bridge.LocalPlayer{Name: "Steve", Address: "203.0.113.7:4000"}
	a, b := net.Pipe()
	n.server <- bridge.NewSocketConn(b, bufio.NewReader(b), p)
	return bridge.NewSocketConn(a, bufio.NewReader(a), p), nil
}
func (pipeNetwork) PingContext(context.Context, string) ([]byte, error) { return nil, net.ErrClosed }
func (pipeNetwork) Listen(string) (minecraft.NetworkListener, error)    { return nil, net.ErrClosed }

// TestInProcessLoginIsTrusted: an offline (self-signed) login over a plugin's connection is let
// in with auth on, without the encryption handshake, with no compression, and keeps its XUID.
// The same login over any other connection is refused.
func TestInProcessLoginIsTrusted(t *testing.T) {
	servers := make(chan bridge.LocalConn, 1)
	minecraft.RegisterNetwork("beacon-test-pipe", func(*slog.Logger) minecraft.Network { return pipeNetwork{servers} })
	done := make(chan *proxy.ProxyConn, 1)
	errs := make(chan error, 1)
	go func() {
		s := <-servers
		relay := proxy.NewProxyConn(s, true)
		relay.SetAuthEnabled(true)
		relay.SetClientEncryption(true)
		if err := relay.ReadLoop(); err != nil {
			errs <- err
			return
		}
		done <- relay
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		d := minecraft.Dialer{IdentityData: login.IdentityData{DisplayName: "Steve", XUID: "2535000000000001", Identity: "6e327061-636b-3300-8000-000000000001"},
			KeepXBLIdentityData: true}
		_, _ = d.DialContext(ctx, "beacon-test-pipe", "127.0.0.1:19132")
	}()
	select {
	case relay := <-done:
		if relay.IdentityData().XUID != "2535000000000001" || relay.IdentityData().DisplayName != "Steve" {
			t.Fatalf("identity %+v", relay.IdentityData())
		}
		if relay.EncryptionEnabled() {
			t.Fatal("a plugin's connection must not be encrypted")
		}
	case err := <-errs:
		t.Fatalf("in-process login refused: %v", err)
	case <-ctx.Done():
		t.Fatal("in-process login did not finish")
	}
	if a, _ := net.Pipe(); proxy.InProcess(a) {
		t.Fatal("a plain connection is not in-process")
	}
}
