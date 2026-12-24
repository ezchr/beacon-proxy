package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ezchr/beacon-proxy/forwarding"
	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/go-jose/go-jose/v4"
	"github.com/pelletier/go-toml/v2"
)

const pluginsTOML = `
[servers]
lobby = { address = "127.0.0.1:19133", forwarding = "endstone" }
plain = "127.0.0.1:19134"
crossfly = { address = "127.0.0.1:19135", transport = "raknet", java-native = true }
try = ["lobby"]

[plugins]
dir = "my-plugins"

[plugins.delta]
listen = "0.0.0.0:25565"
sign-logins = false

[plugins.other]
enabled = false
`

func TestPluginsConfig(t *testing.T) {
	var tc tomlConfig
	if err := toml.Unmarshal([]byte(pluginsTOML), &tc); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir()) // forwarding.secret is made here
	cfg, err := tc.fileConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PluginsDir != "my-plugins" {
		t.Errorf("dir %q", cfg.PluginsDir)
	}
	d := cfg.Plugins["delta"]
	if !d.Enabled || d.Settings["listen"] != "0.0.0.0:25565" || len(d.Deny) != 1 || d.Deny[0] != plugins.PermSignLogins {
		t.Errorf("delta %+v", d)
	}
	if cfg.Plugins["other"].Enabled {
		t.Error("other is enabled")
	}
	bs := pluginBackends(cfg.Servers)
	byName := map[string]plugins.Backend{}
	for _, b := range bs {
		byName[b.Name] = b
	}
	if b := byName["lobby"]; b.Forwarding != "endstone" || b.Transport != "nethernet" || b.Address != "http://127.0.0.1:19133" || b.JavaNative {
		t.Errorf("lobby %+v", b)
	}
	if b := byName["plain"]; b.Forwarding != "beacon" {
		t.Errorf("plain %+v", b)
	}
	if b := byName["crossfly"]; !b.JavaNative || b.Transport != "raknet" || b.Address != "127.0.0.1:19135" {
		t.Errorf("crossfly %+v", b)
	}

	var bad tomlConfig
	_ = toml.Unmarshal([]byte("[servers]\na=\"127.0.0.1:1\"\n[plugins]\ndelta = 1\n"), &bad)
	if _, err := bad.fileConfig(); err == nil || !strings.Contains(err.Error(), "[plugins.delta]") {
		t.Errorf("a plugin setting outside its table: %v", err)
	}
}

func TestPluginSign(t *testing.T) {
	t.Chdir(t.TempDir()) // the forwarding key is made here
	runningMu.Lock()
	running = FileConfig{ForwardingSecret: []byte("s3cret"), Servers: []bridge.ServerConfig{
		{Name: "lobby", Address: "127.0.0.1:1", Forwarding: bridge.ForwardingEndstone},
		{Name: "df", Address: "127.0.0.1:2"},
	}}
	runningMu.Unlock()
	h := pluginHost{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var refused *plugins.Refusal
	if _, err := h.Sign("delta", plugins.SignRequest{Backend: "df", IdentityPublicKey: "PUB", Player: plugins.Player{XUID: "1"}}); !errors.As(err, &refused) {
		t.Errorf("signed before bans could be checked: %v", err)
	}
	network = &bridge.Network{Servers: running.Servers, Default: "lobby", Dir: t.TempDir(), Log: h.log}
	defer func() { network = nil }()
	if err := network.Init(); err != nil {
		t.Fatal(err)
	}

	// Endstone: the token keeps the client's cpk and is signed with the forwarding key.
	claims := map[string]json.RawMessage{"xid": json.RawMessage(`"2535000000000001"`), "xname": json.RawMessage(`"Steve"`),
		"cpk": json.RawMessage(`"CLIENTKEY"`)}
	res, err := h.Sign("delta", plugins.SignRequest{Backend: "LOBBY", Player: plugins.Player{Name: "Steve", Address: "203.0.113.5:4000"}, Claims: claims})
	if err != nil {
		t.Fatal(err)
	}
	key, err := bridge.EndstoneKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := jose.ParseSigned(res.Token, []jose.SignatureAlgorithm{jose.ES384})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := sig.Verify(&key.PublicKey)
	if err != nil {
		t.Fatalf("token not signed with the forwarding key: %v", err)
	}
	var got map[string]any
	_ = json.Unmarshal(payload, &got)
	if got["cpk"] != "CLIENTKEY" || got["xid"] != "2535000000000001" {
		t.Errorf("claims %v", got)
	}
	info, _ := got["endgate:player_info"].(map[string]any)
	if info["address"] != "203.0.113.5" {
		t.Errorf("player info %v", got["endgate:player_info"])
	}
	if _, err := h.Sign("delta", plugins.SignRequest{Backend: "lobby", Claims: map[string]json.RawMessage{"xid": json.RawMessage(`"1"`)}}); err == nil {
		t.Error("signed claims without a cpk")
	}

	// Beacon: a claim the forwarding package accepts for that server and key.
	res, err = h.Sign("delta", plugins.SignRequest{Backend: "df", IdentityPublicKey: "PUB",
		Player: plugins.Player{XUID: "2535000000000002", Name: "Alex", Identity: "uuid", Address: "203.0.113.6:1"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Field != forwarding.Field {
		t.Errorf("field %q", res.Field)
	}
	cd, _ := json.Marshal(map[string]json.RawMessage{res.Field: res.Claim})
	v := &forwarding.Verifier{Secret: []byte("s3cret"), Server: "df"}
	c, err := v.Verify(cd, "PUB")
	if err != nil || c.XUID != "2535000000000002" {
		t.Fatalf("claim %+v: %v", c, err)
	}
	if _, err := v.Verify(cd, "OTHERKEY"); err == nil {
		t.Error("claim accepted for another key")
	}

	if _, err := h.Sign("delta", plugins.SignRequest{Backend: "nope"}); err == nil {
		t.Error("signed for an unknown server")
	}
}
