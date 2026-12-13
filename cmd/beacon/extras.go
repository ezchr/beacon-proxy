package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ezchr/beacon-proxy/internal/xbl/friendactivity"
)

// errBroadcastStopped ends a broadcast that /beacon reload removed or moved to another account: its
// sessions are left, so its world goes off the old account's Friends tab at once. Players it
// relayed stay on: their connections run on processCtx, not on the broadcast's.
var errBroadcastStopped = errors.New("broadcast stopped by reload")

// processCtx lives as long as Beacon: relayed players' connections run on it, so a broadcast that
// stops never takes its players with it.
var processCtx = context.Background()

// extraRun is one running [[broadcast.extra]].
type extraRun struct {
	b      BroadcastConfig
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// extraSet starts and stops the extra broadcasts; reload changes it.
type extraSet struct {
	mu   sync.Mutex
	runs map[string]*extraRun
	// start runs one broadcast until ctx ends; runExtraBroadcast, or a stand-in in tests.
	start func(ctx context.Context, b BroadcastConfig)
	// stopWait bounds how long a replaced broadcast may take to leave its sessions before the
	// new one starts anyway.
	stopWait time.Duration
}

var extras *extraSet

func newExtraSet(start func(ctx context.Context, b BroadcastConfig)) *extraSet {
	return &extraSet{runs: map[string]*extraRun{}, start: start, stopWait: 20 * time.Second}
}

// startExtras starts every extra broadcast and keeps the set for reload.
func startExtras(ctx context.Context, list []BroadcastConfig, cfg func() FileConfig, allowXUID func(string) bool,
	friendActivity *friendactivity.Store, debug bool, log *slog.Logger) {
	extras = newExtraSet(func(bctx context.Context, b BroadcastConfig) {
		log.Info("starting extra broadcast", "broadcast", b.Name, "tokenFile", b.TokenFile, "worldName", b.WorldName)
		runExtraBroadcast(bctx, b, cfg(), allowXUID, friendActivity, debug, log)
	})
	go func() { <-ctx.Done(); extras.stopAll() }()
	for _, b := range list {
		extras.launch(ctx, b, nil)
	}
}

// launch starts b once after (an old run of the same name) has ended. Called with mu held or
// before the set is shared.
func (s *extraSet) launch(ctx context.Context, b BroadcastConfig, after *extraRun) {
	bctx, cancel := context.WithCancelCause(ctx)
	r := &extraRun{b: b, cancel: cancel, done: make(chan struct{})}
	s.runs[b.Name] = r
	go func() {
		defer close(r.done)
		if after != nil {
			select {
			case <-after.done:
			case <-time.After(s.stopWait):
			}
		}
		if bctx.Err() == nil {
			s.start(bctx, b)
		}
	}()
}

func (s *extraSet) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		r.cancel(context.Canceled)
	}
}

// names is the running broadcasts' names, sorted.
func (s *extraSet) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for n := range s.runs {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// reload makes the running extra broadcasts match want: a removed one stops (its world leaves the
// Friends tab), a new one signs in and starts, one with another token-file stops and starts again
// under the new account. Other settings are not compared here: reloadWorlds applies them in place.
func (s *extraSet) reload(ctx context.Context, want []BroadcastConfig) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	keep := map[string]bool{}
	for _, b := range want {
		keep[b.Name] = true
		old, ok := s.runs[b.Name]
		switch {
		case !ok:
			s.launch(ctx, b, nil)
			out = append(out, fmt.Sprintf("Friends tab %s: new world, signing in with %s", b.Name, b.TokenFile))
		case old.b.TokenFile != b.TokenFile:
			old.cancel(errBroadcastStopped)
			s.launch(ctx, b, old)
			out = append(out, fmt.Sprintf("Friends tab %s: account %s -> %s, the world moves to the new account (players on it stay on)", b.Name, old.b.TokenFile, b.TokenFile))
		default:
			old.b = b
		}
	}
	for name, r := range s.runs {
		if !keep[name] {
			r.cancel(errBroadcastStopped)
			delete(s.runs, name)
			liveWorlds.Delete(name)
			out = append(out, fmt.Sprintf("Friends tab %s: removed, the world leaves the Friends tab (players on it stay on)", name))
		}
	}
	slices.Sort(out)
	return out
}

// listingWorlds is the listing toggle's world list for these extras, the main world first.
func listingWorlds(extraNames []string) []string {
	return append([]string{mainWorld}, extraNames...)
}
