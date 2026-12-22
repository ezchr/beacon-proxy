package main

import (
	"os"
	"testing"
)

func TestNetherNetDefaults(t *testing.T) {
	inDir(t)
	cfg, err := loadBeaconConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NetherNetEncryption || !cfg.NetherNetIPv6 || cfg.NetherNetUDPPort != 0 {
		t.Fatalf("defaults: encryption %v ipv6 %v port %d", cfg.NetherNetEncryption, cfg.NetherNetIPv6, cfg.NetherNetUDPPort)
	}
}

func TestNetherNetKeys(t *testing.T) {
	inDir(t)
	_ = os.WriteFile(tomlConfigFile, []byte(`
[servers]
lobby = "127.0.0.1:19133"
[advanced]
nethernet-udp-port = 19200
nethernet-ipv6 = false
nethernet-encryption = true
`), 0o644)
	cfg, err := loadBeaconConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.NetherNetEncryption || cfg.NetherNetIPv6 || cfg.NetherNetUDPPort != 19200 {
		t.Fatalf("keys: encryption %v ipv6 %v port %d", cfg.NetherNetEncryption, cfg.NetherNetIPv6, cfg.NetherNetUDPPort)
	}

	_ = os.WriteFile(tomlConfigFile, []byte("[servers]\nlobby = \"127.0.0.1:19133\"\n[advanced]\nnethernet-udp-port = 70000\n"), 0o644)
	if _, err := loadBeaconConfig(); err == nil {
		t.Fatal("nethernet-udp-port 70000 accepted")
	}
}
