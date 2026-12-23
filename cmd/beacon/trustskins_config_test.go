package main

import (
	"testing"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

func TestTrustSkinsIsOnUnlessTurnedOff(t *testing.T) {
	off, on := false, true
	for _, c := range []struct {
		set  *bool
		want bool
	}{{nil, true}, {&on, true}, {&off, false}} {
		_, _ = tomlConfig{TrustSkins: c.set}.fileConfig() // no servers: an error, after the setting is applied
		if got := bridge.TrustSkins.Load(); got != c.want {
			t.Errorf("trust-skins %v: %v", c.set, got)
		}
	}
}
