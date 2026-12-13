package bridge

import (
	"fmt"
	"sync"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// DefaultNetherNetUDPPort is the one UDP port every NetherNet player connection uses unless
// beacon.toml says otherwise. Hive does the same with 19200 on each of its game servers.
const DefaultNetherNetUDPPort = 19200

// sharedMuxes holds one ICE UDP mux per port for the life of the process. The Friends-tab
// listener is rebuilt on every session cycle while its players stay connected, and the direct-ip
// door runs beside it: they all share the socket instead of each trying to bind the port again.
var (
	sharedMuxMu sync.Mutex
	sharedMuxes = map[string]ice.UDPMux{}
)

// netherNetSettings returns the WebRTC settings for connections players open to this process:
// IPv4 candidates only unless cfg.NetherNetIPv6, and, when cfg.NetherNetUDPPort is set, every
// connection on that one UDP port (a mux tells them apart by ICE username).
func netherNetSettings(cfg Config) (webrtc.SettingEngine, error) {
	return netherNetSettingsWith(cfg, false)
}

// netherNetSettingsWith is netherNetSettings, with loopback candidates for tests on one machine.
func netherNetSettingsWith(cfg Config, loopback bool) (webrtc.SettingEngine, error) {
	settings := webrtc.SettingEngine{}
	networks := []webrtc.NetworkType{webrtc.NetworkTypeUDP4}
	iceNetworks := []ice.NetworkType{ice.NetworkTypeUDP4}
	if cfg.NetherNetIPv6 {
		networks = append(networks, webrtc.NetworkTypeUDP6)
		iceNetworks = append(iceNetworks, ice.NetworkTypeUDP6)
	}
	settings.SetNetworkTypes(networks)
	if loopback {
		settings.SetIncludeLoopbackCandidate(true)
	}

	if cfg.NetherNetUDPPort <= 0 {
		// A random port per connection. The fixed 4-character ICE username matches what Bedrock's
		// own implementation emits; pion's 16-character default may exceed what the client's STUN
		// parser accepts. With the mux below this cannot be used: the mux routes packets by the
		// local username, so every connection needs its own.
		settings.SetICECredentials(randomICEString(4), randomICEString(24))
		return settings, nil
	}

	key := fmt.Sprintf("%d/%v/%v", cfg.NetherNetUDPPort, cfg.NetherNetIPv6, loopback)
	sharedMuxMu.Lock()
	defer sharedMuxMu.Unlock()
	mux, ok := sharedMuxes[key]
	if !ok {
		opts := []ice.UDPMuxFromPortOption{ice.UDPMuxFromPortWithNetworks(iceNetworks...)}
		if loopback {
			opts = append(opts, ice.UDPMuxFromPortWithLoopback())
		}
		m, err := ice.NewMultiUDPMuxFromPort(cfg.NetherNetUDPPort, opts...)
		if err != nil {
			return settings, fmt.Errorf("listen on nethernet udp port %d: %w", cfg.NetherNetUDPPort, err)
		}
		mux = m
		sharedMuxes[key] = mux
	}
	settings.SetICEUDPMux(mux)
	return settings, nil
}
