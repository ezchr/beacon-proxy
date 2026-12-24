package bridge

import (
	"testing"

	"github.com/df-mc/go-nethernet"
)

// The direct-IP door's Host is found again by the client's NetherNet id.
func TestJoinHost(t *testing.T) {
	rememberJoinHost("4242", "play.example.com:19132")
	if got := joinHostOf(&nethernet.Addr{NetworkID: "4242"}); got != "play.example.com:19132" {
		t.Fatalf("join host %q", got)
	}
	if got := joinHostOf(&nethernet.Addr{NetworkID: "1"}); got != "" {
		t.Fatalf("unknown connection's host %q", got)
	}
}
