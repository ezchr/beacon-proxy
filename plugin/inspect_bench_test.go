package plugin_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/ezchr/beacon-proxy/plugin"
)

// benchPlugin drops the packets that start with a 1.
func benchPlugin(b *plugin.Beacon) error {
	_, err := b.Inspect(plugin.Inspect{FromClient: []uint32{144}, FromServer: []uint32{111}, Start: func(*plugin.InspectedPlayer) *plugin.Inspector {
		return &plugin.Inspector{Client: func(_ uint32, b []byte) bool { return b[0] != 1 }, Batch: func(plugin.Batch) {}}
	}})
	return err
}

// TestInspectWait measures how long a player's packet waits for a plugin, with 100 players sending
// 200 packets a second and getting as many batches.
func TestInspectWait(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bench")
	_ = os.MkdirAll(dir, 0o755)
	self, _ := os.Executable()
	_ = os.WriteFile(filepath.Join(dir, plugins.ManifestFile), fmt.Appendf(nil, "name = \"bench\"\nversion = \"1\"\napi-version = 3\ncommand = [%q]\npermissions = [\"inspect\"]\n", self), 0o644)
	t.Setenv("PLUGIN_BENCH", "1")
	m := &plugins.Manager{Dir: filepath.Dir(dir), Host: host{&bridge.Network{}, slog.Default()}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), StopTimeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	defer func() { cancel(); m.Wait() }()
	const players = 100
	var all []bridge.Inspection
	for range players {
		all = append(all, m.Inspect(func() bridge.InspectedPlayer { return bridge.InspectedPlayer{} }, func() bridge.InspectedState { return bridge.InspectedState{} }))
	}
	if !until(func() bool { return all[players-1].Active() }) {
		t.Fatal("the plugin never inspected")
	}
	took := make(chan []time.Duration, players)
	batch := [][]byte{append([]byte{111}, strings.Repeat("x", 40)...)}
	for i, in := range all {
		go func() {
			time.Sleep(time.Duration(i) * 500 * time.Microsecond)
			var mine []time.Duration
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
			for n := range 100 {
				<-tick.C
				in.Batch(uint64(n+1), "s", 5, batch)
				at := time.Now()
				for k := range 10 { // ten in a row: Windows' clock is too coarse for one
					pk := make([]byte, 120)
					pk[0] = byte(k % 2)
					if in.Client(144, pk) != (k%2 == 0) {
						t.Error("not the plugin's answer")
					}
				}
				mine = append(mine, time.Since(at)/10)
			}
			took <- mine
		}()
	}
	var d []time.Duration
	for range players {
		d = append(d, <-took...)
	}
	slices.Sort(d)
	t.Logf("%d times ten packets: half waited under %s, 99%% under %s, the longest %s", len(d), d[len(d)/2], d[len(d)*99/100], d[len(d)-1])
	if d[len(d)*99/100] > 50*time.Millisecond {
		t.Error("packets wait too long for a plugin")
	}
}
