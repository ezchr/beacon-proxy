// Command beacon broadcasts a Bedrock server over Xbox Live as a joinable Friends-tab world,
// and relays players between your servers, so that they can switch without leaving the game.
// See the README.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ezchr/beacon-proxy/internal/atomicfile"
	"io"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/invitequeue"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/ezchr/beacon-proxy/internal/scraper"
	"github.com/ezchr/beacon-proxy/internal/session"
	"github.com/ezchr/beacon-proxy/internal/worlds"
	"github.com/ezchr/beacon-proxy/internal/xbl"
	"github.com/ezchr/beacon-proxy/internal/xbl/friendactivity"
	"github.com/sandertv/gophertunnel/minecraft/auth"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"golang.org/x/oauth2"
)

// deviceAuth uses gophertunnel's AndroidConfig: client ID 0000000048183522, the Minecraft
// Bedrock (Android) title ID. This MUST be a real Minecraft Bedrock title client ID.
//
// Xbox Live's SISU flow issues an XSTS token carrying a *title* claim, and the Minecraft
// session directory service config (SCID 4fc10100-...) is only accessible to tokens bearing
// Minecraft's own title. An earlier version of this file used NetherConnect's preview client
// ID (00000000403fc600) - the sign-in page then reads "Minecraft beta", and every session
// directory call fails with:
//
//	403: The requested service config cannot be accessed.
//
// MCXboxBroadcast uses this same Android title ID (BEDROCK_ANDROID_TITLE_ID) for the same
// reason.
var deviceAuth = auth.AndroidConfig

const tokenCacheFile = "token.json"

// errTokenRenewal marks a runSession exit as our own proactive, scheduled restart ahead of MC
// token expiry (see the ValidUntil comment in runSession) rather than an actual failure, so
// main's retry loop can restart immediately without logging it as an error or growing backoff.
// loginVerifier checks players' Xbox logins (main).
var loginVerifier *session.Session

var errTokenRenewal = errors.New("proactive session renewal")

func main() {
	if len(os.Args) > 1 {
		log := slog.New(newConsoleHandler(os.Stdout, slog.LevelInfo))
		slog.SetDefault(log)
		switch os.Args[1] {
		case "accounts":
			exit(runAccounts(os.Args[2:], log))
		case "scrape":
			scraper.Main(os.Args[2:])
			return
		case "worlds":
			worlds.Main(os.Args[2:])
			return
		}
	}
	opt, err := parseOptions(os.Args[1:])
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "%v\n\n%s", err, usage)
		os.Exit(2)
	case opt.help:
		fmt.Print(usage)
		return
	case opt.version:
		fmt.Println("beacon", pluginHost{}.Version())
		return
	}
	debug, offline := opt.debug, opt.offline
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	log := slog.New(newConsoleHandler(os.Stdout, level))
	slog.SetDefault(log)

	// `-login [FILE]`: sign in (or reuse FILE's cached token) and broadcast as an EXTRA
	// broadcaster under that account, in THIS process, until Ctrl+C - a standalone
	// broadcast-only run, not a one-shot sign-in step. It does not touch beacon.toml and does
	// not require restarting whatever main relay process is already running: this is meant to
	// be started and left running as its own process, the same way the main relay is, just
	// scoped to one extra account. See runLoginBroadcast in broadcasts.go.
	//
	// FILE is optional. Given with no FILE, it picks the next unused "tokenN.json" itself
	// (token2.json, token3.json, ... - token.json is always the primary) so running
	// `-login` repeatedly, once per extra account, needs no filename bookkeeping.
	//
	// It still shares beacon.toml's BACKEND settings (transport/address/compression/allowed
	// XUIDs) - those describe the server being broadcast, not the account - but starts neither
	// a ping server nor a direct-IP door: both are already running in the main relay process
	// and a second one here would either fight over the same port or duplicate the front door.
	args := os.Args[1:]
	for i, a := range args {
		if a == "-login" || a == "--login" {
			file := ""
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				file = args[i+1]
			}
			if file == "" {
				file = nextTokenFile(".")
				fmt.Printf("No filename given - using %s (the next unused tokenN.json).\n", file)
			}
			// -no-friend-accept, anywhere on the line: this account leaves friend requests to its
			// owner instead of auto-accepting them (see FileConfig.NoFriendAccept).
			noFriendAccept := slices.Contains(args, "-no-friend-accept") || slices.Contains(args, "--no-friend-accept")
			runLoginBroadcast(file, debug, noFriendAccept, log)
			return
		}
	}

	cfg, err := loadBeaconConfig()
	if err != nil {
		log.Error("failed to load beacon.toml", "err", err)
		exit(1)
	}
	if configCreated {
		fmt.Println("\nWelcome to Beacon. This folder now has:\n" +
			"  beacon.toml        the settings, explained inside\n" +
			"  forwarding.secret  the secret your servers use to trust Beacon (keep it private)\n\n" +
			"Next: open beacon.toml, put your servers under [servers], set each server up as the\n" +
			"README says, then start Beacon again. It will then ask you to sign in with the Xbox\n" +
			"account that hosts your world.")
		waitIfOwnConsole()
		return
	}
	for _, note := range cfg.Notes {
		if rest, ok := strings.CutPrefix(note, "WARNING: "); ok {
			log.Warn("config: " + rest)
		} else {
			log.Info("config: " + note)
		}
	}
	if d := sharedPlayerDrift(cfg); d != nil {
		log.Info("advertised player count drifts", "min", d.min, "max", d.max, "maxStep", d.maxStep,
			"every", d.interval, "start", d.Current())
	}

	// Records the last time each connecting friend actually reached a real backend, so
	// tools/friends/pruneinactive can later tell apart a friend who genuinely never plays from one
	// who simply has not connected in a while. See friendactivity's own package doc for why this
	// is a plain file the relay writes rather than something pruneinactive computes itself - it
	// has no other way to know who has actually joined.
	friendActivity, err := friendactivity.Open("friend_activity.txt", log)
	if err != nil {
		log.Error("failed to open friend activity file", "err", err)
		exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	processCtx = ctx
	go runConsole(ctx, os.Stdin, stop, log)
	running = cfg
	applyLive(cfg)
	bridge.ReloadHook = reloadConfig
	bridge.ReloadPluginNames = func() []string {
		if pluginManager == nil {
			return nil
		}
		return pluginManager.Names()
	}

	// Plugins (plugins.go, docs/plugins.md): started before the sign-in so a plugin never waits on
	// Xbox Live; they stop when Beacon does.
	pluginCtx, stopPlugins := context.WithCancel(ctx)
	offlineMode, stopBeacon = offline, stop
	startPlugins(pluginCtx, cfg, log)
	defer func() {
		stopPlugins()
		pluginManager.Wait()
	}()
	if offline {
		bridge.LoadClosed()
		// -offline: beacon.toml and the plugins only. No Xbox sign-in, no broadcast, no control
		// port and no door for Bedrock players: for trying plugins against test servers without
		// touching any account.
		log.Warn("offline mode: no sign-in, no broadcast, no door for Bedrock players; only plugins run (type test for test players, end to stop)")
		<-ctx.Done()
		return
	}

	// The primary broadcast's account (token.json). Signed in here, before the per-broadcast
	// code, because the direct-IP front door below also relays with this account's identity.
	// Its identity/RTA/friend-request/session setup now lives in runBroadcast (broadcasts.go),
	// which also runs each of cfg.ExtraBroadcasts under its own account.
	// Players' logins are always checked with Minecraft's public keys, never through an account.
	loginVerifier, err = session.VerifierSession(ctx)
	if err != nil {
		log.Error("failed to reach Minecraft's services", "err", err)
		exit(1)
	}
	var authSession *session.Session
	// BEACON_LOCAL_ONLY=1: no Xbox account and no Friends-tab world, only the address in bind (a
	// local relay for tests, e.g. with BEACON_CAPTURE_DIR). Servers must be RakNet or TCP.
	localOnly := os.Getenv("BEACON_LOCAL_ONLY") == "1"
	if localOnly {
		if !cfg.RelayDirectIP {
			log.Error("BEACON_LOCAL_ONLY needs bind in beacon.toml")
			exit(1)
		}
		log.Info("local only: no account, no Friends-tab world")
	} else {
		tokSrc, err := tokenSource(log, tokenCacheFile, "primary")
		if err != nil {
			log.Error("failed to authenticate", "err", err)
			exit(1)
		}
		if authSession, err = session.SessionFromTokenSource(tokSrc, deviceAuth, ctx); err != nil {
			log.Error("failed to start minecraft auth session", "err", err)
			exit(1)
		}
	}

	// --- The control port (control.go): the ping API for the BDS ping plugin, every broadcast's
	// invite controls, and pprof under -debug - one loopback-only server for the process, bound to
	// 127.0.0.1 so none of it is reachable from the internet. Without it the relay still
	// broadcasts; only those controls are missing.
	controlAddr := fmt.Sprintf("127.0.0.1:%d", cfg.ControlPort)
	control := newControlServer(debug)
	if cfg.ControlOnDirectIP && cfg.RelayDirectIP {
		controlSrv = control
		log.Info("control routes served on the direct-ip door", "addr", cfg.RelayDirectIPListenAddress, "pprof", debug)
	} else if err := control.listen(ctx, controlAddr, log); err != nil {
		log.Error("could not open the control port - ping, invites and pprof are off for this run "+
			"(another relay on this machine may be using it: give each its own control_port)",
			"addr", controlAddr, "err", err)
	} else {
		controlSrv = control
		log.Info("control port listening", "addr", controlAddr, "pprof", debug)
	}

	if cfg.ListingToggle {
		worlds := []string{mainWorld}
		for _, b := range cfg.ExtraBroadcasts {
			worlds = append(worlds, b.Name)
		}
		listing = newListingGate("listing_state.json", worlds, log)
		log.Info("friends-tab listing toggle on: /broadcast on|off [world] in game, or the control port's /listing/on|off", "listed", listing.On())
	}
	bridge.LoadClosed()
	if network, err = setupNetwork(cfg, authSession, log); err != nil {
		log.Error("invalid [servers] in beacon.toml", "err", err)
		exit(1)
	}
	var allowXUID func(string) bool
	if len(cfg.AllowedXUIDs) > 0 {
		allowed := make(map[string]bool, len(cfg.AllowedXUIDs))
		for _, x := range cfg.AllowedXUIDs {
			allowed[x] = true
		}
		allowXUID = func(x string) bool { return allowed[x] }
	}

	switch strings.ToLower(cfg.Compression) {
	case "", "snappy":
		proxy.DefaultCompression = packet.SnappyCompression
	case "flate", "deflate", "zlib":
		proxy.DefaultCompression = packet.FlateCompression
	case "none", "nop", "off":
		proxy.DefaultCompression = packet.NopCompression
	default:
		log.Warn("unknown compression in config, falling back to snappy", "value", cfg.Compression)
		proxy.DefaultCompression = packet.SnappyCompression
	}
	if cfg.CompressionThreshold > 0 {
		proxy.DefaultCompressionThreshold = cfg.CompressionThreshold
	}
	log.Info("packet compression configured",
		"algorithm", cfg.Compression, "threshold", proxy.DefaultCompressionThreshold)
	// Resolve and sanity-check the backend transport before announcing the world. A bad address
	// or a backend that isn't actually speaking NetherNet is worth failing/warning about here,
	// rather than letting it surface as an unexplained stall on the first player's join.
	backendTransport := strings.ToLower(strings.TrimSpace(cfg.BackendTransport))
	if network != nil {
		log.Info("network mode: players can move between servers", "servers", network.ServerNames(), "default", network.DefaultServer())
		worlds := map[string]string{"main": cfg.FirstServer}
		for _, b := range cfg.ExtraBroadcasts {
			worlds[b.Name] = b.Server
		}
		for world, first := range worlds {
			if first != "" && !slices.ContainsFunc(network.ServerNames(), func(n string) bool { return strings.EqualFold(n, first) }) {
				log.Warn("a Friends-tab world's server is not in [servers]: its players join the default server", "world", world, "server", first)
			}
		}
		backendTransport = "network"
	}
	switch backendTransport {
	case "network":
	case "", bridge.TransportRakNet:
		log.Info("relaying into backend over raknet", "address", cfg.ServerAddress)
	case bridge.TransportNetherNet, bridge.TransportNetherNetNoRelay:
		normalized, err := bridge.NormalizeNetherNetAddress(cfg.NetherNetBackendAddress)
		if err != nil {
			log.Error("invalid server address in beacon.toml", "err", err)
			exit(1)
		}
		if strings.EqualFold(strings.TrimSpace(cfg.BackendTransport), bridge.TransportNetherNetNoRelay) {
			// The direct-IP door relays through HandleConn, which has no backend leg to dial in
			// this mode, so every join through it would fail. Refuse the combination outright
			// rather than advertise a door that cannot work: in no-relay mode the proxy in front
			// (nginx) should route direct-IP players to the backend itself.
			if cfg.RelayDirectIP {
				log.Error("relay_direct_ip cannot be used with backend_transport \"nethernet-norelay\": " +
					"set relay_direct_ip to false and point direct-IP traffic at the backend")
				exit(1)
			}
			// Worth stating plainly in the log: in this mode the backend is exposed to players
			// directly, so it is the backend - not this process - that has to authenticate them.
			// Nothing here can tell whether it does. Behind a relay each of these was safe to leave
			// off, because the relay had checked the login already.
			log.Info("no-relay mode: players will negotiate straight to the backend",
				"address", normalized)
			log.Warn("no-relay mode leaves player authentication to the backend - make sure it " +
				"verifies Xbox Live logins itself. BDS: online-mode=true. Dragonfly: point " +
				"server_address at a listener with authentication on, not the " +
				"auth-disabled one the relay used. Geyser: validate-bedrock-login: true, and bind " +
				"an address players can reach")
		} else {
			log.Info("relaying into backend over nethernet", "address", normalized)
		}
		// Warn rather than exit: the backend may simply not be up yet, and the relay is useful
		// the moment it is. Each join re-dials anyway, so this recovers on its own.
		probeCtx, cancelProbe := context.WithTimeout(ctx, 10*time.Second)
		if err := bridge.ProbeNetherNetBackend(probeCtx, normalized, log); err != nil {
			log.Warn("backend did not answer the nethernet capability probe - joins will fail until it does", "err", err)
		}
		cancelProbe()
	default:
		log.Error("unknown backend_transport in beacon.toml - use \"raknet\", \"nethernet\" or \"nethernet-norelay\"",
			"value", cfg.BackendTransport)
		exit(1)
	}
	// Second front door: direct-IP joins. Started once for the process (not per Xbox Live
	// session) because it has no dependency on Xbox Live signaling - it only needs the backend.
	// It is handed the same bridge.Config the Friends-tab listener gets below, which is what
	// makes both paths resolve a player to one backend record.
	if cfg.RelayDirectIP {
		doorTLSConfig, err := doorTLS(ctx, cfg, log)
		if err != nil {
			log.Error("https for joining by address", "err", err)
			exit(1)
		}
		door := bridge.DirectIPConfig{
			KeyFile:       "direct-ip.key",
			TLS:           doorTLSConfig,
			ListenAddress: cfg.RelayDirectIPListenAddress,
			WorldName:     cfg.WorldName,
			MaxPlayers:    cfg.MaxPlayers,
			Protocol:      cfg.Protocol,
			Version:       cfg.Version,
			Relay:         directIPRelay(relayConfig(withoutFirstServer(cfg), authSession, allowXUID, friendActivity, log)),
			Extra:         directIPExtra(cfg, control),
			Log:           log,
		}
		if err := bridge.StartDirectIP(ctx, door); err != nil {
			log.Error("failed to start direct-ip front door", "err", err)
			exit(1)
		}
		// Older games join by address over RakNet. Not having it stops nobody else.
		if err := bridge.StartRakNet(ctx, door); err != nil {
			log.Warn("older versions can't join by address", "err", err)
		}
	} else {
		log.Info("direct-ip front door disabled (set relay_direct_ip to turn it on)")
	}

	for _, l := range bridge.DebugAtStart() {
		log.Info("BEACON_DEBUG: " + l)
	}
	log.Info("running - type help for commands, end to stop")
	if localOnly {
		<-ctx.Done()
		return
	}

	// Extra broadcasts (config extra_broadcasts, see broadcasts.go): each signs in its own
	// account and runs in the background; a problem with one never stops the others.
	// /beacon reload adds, removes and moves them to other accounts (extras.go).
	extraList, problems := resolveBroadcasts(cfg)
	for _, p := range problems {
		log.Error(p)
	}
	startExtras(ctx, extraList, func() FileConfig {
		runningMu.Lock()
		defer runningMu.Unlock()
		return running
	}, allowXUID, friendActivity, debug, log)

	// The primary broadcast runs on this goroutine until shutdown, as before. If its account
	// can't get going at all, the process exits - exactly the old behaviour.
	primaryCfg := cfg
	primaryCfg.ExtraBroadcasts = nil
	if err := runBroadcast(ctx, "primary", authSession, primaryCfg, allowXUID, friendActivity, debug, log); err != nil && ctx.Err() == nil {
		log.Error("primary broadcast failed to start", "err", err)
		exit(1)
	}
}

// runSession builds a fresh NetherNet listener and Xbox Live session, then serves connections
// until the listener dies or ctx is cancelled. Called in a loop by main so a signaling-side
// disconnect (expected to happen periodically - see the comment above the call site) results in
// a clean reconnect instead of the process going idle.
func runSession(ctx context.Context, authSession *session.Session, rta *xbl.RTA, xuid, sessionID string,
	netherNetID uint64, cfg FileConfig, allowXUID func(string) bool, friendActivity *friendactivity.Store, debug bool, log *slog.Logger) (string, uint64, error) {

	// Re-read every call, not passed in once by the caller: the RTA websocket can reconnect
	// mid-process (main's own goroutine handles that independently), which changes this value -
	// see RTA.ConnectionID's doc comment for why a stale one here breaks session creation.
	connectionID, err := rta.ConnectionID(ctx)
	if err != nil {
		return sessionID, netherNetID, fmt.Errorf("obtain rta connection id: %w", err)
	}

	// Built once here and used for both bridge.Listen and ln.Serve: Listen needs it to decide
	// whether each signaling transport gets a listener or a no-relay broker, and the two must not
	// be able to disagree about the transport.
	// The Friends-tab settings /beacon reload can change while the world runs (liveworld.go): read
	// through now() so every update uses the current ones.
	live := liveWorldFor(cfg.BroadcastName, cfg)
	now := func() FileConfig { return live.settings().apply(cfg) }
	// worldCounted: the Friends tab shows the players who joined through this world.
	worldCounted := func() bool {
		c := now()
		return c.WorldPlayers != nil && !countsNetwork(c) && !countsServer(c)
	}
	relayCfg := relayConfig(cfg, authSession, allowXUID, friendActivity, log)
	relayCfg.FirstServerFunc = func() string { return live.settings().Server }
	relayCfg.OnlyAllowedFunc = func() bool { return live.settings().OnlyAllowed }
	relayCfg.World = cfg.HostName
	if relayCfg.World == "" {
		relayCfg.World = cfg.WorldName
	}

	ln, netherNetID, pmsgID, err := bridge.Listen(ctx, authSession, netherNetID, relayCfg, log)
	if err != nil {
		return sessionID, netherNetID, fmt.Errorf("start nethernet listener: %w", err)
	}
	defer ln.Close() // also when the session below never starts
	log.Info("nethernet listeners ready", "netherNetID", netherNetID, "pmsgID", pmsgID)

	// Player count shown on the Friends tab: fake_player_count, drifting inside
	// fake_player_drift's range when that is set, or else the backend's real count - never
	// below 1 - see advertisedPlayers.
	realCount := advertisesRealPlayers(cfg)
	if realCount && !worldCounted() {
		// Read once now so the session is created with the real number rather than the floor.
		if _, err := refreshRealPlayers(ctx, now()); err != nil {
			log.Warn("could not read the backend's player count; advertising 1 until it answers", "err", err)
		}
	}
	worldInfo := func() xbl.Config {
		c := now()
		return xbl.Config{
			HostName:   c.HostName,
			WorldName:  cmp.Or(c.FriendsWorldName, c.WorldName),
			Players:    advertisedPlayers(c),
			MaxPlayers: c.MaxPlayers,
			Protocol:   cfg.Protocol,
			Version:    cfg.Version,
		}
	}

	xblSession := xbl.New(authSession, xuid, sessionID, connectionID, pmsgID, netherNetID, log)
	sessionID = xblSession.SessionID()
	xblSession.SetWorldInfo(worldInfo())
	// The world's sessions: more open as each fills up (rollover.go).
	sessions := &sessionSet{auth: authSession, xuid: xuid, pmsgID: pmsgID, netherNetID: netherNetID,
		broadcast: cfg.BroadcastName, cap: sessionCap(), worldInfo: worldInfo, log: log,
		list: []*xbl.Session{xblSession}}
	updateAll := func(ctx context.Context) error {
		var first error
		for _, xs := range sessions.all() {
			xs.SetWorldInfo(worldInfo())
			if err := xs.Update(ctx); err != nil && first == nil {
				first = err
			}
		}
		return first
	}

	sessionCtx, cancelSession := context.WithCancelCause(ctx)
	defer cancelSession(nil)
	if listing != nil {
		go func() {
			if listing.waitOff(sessionCtx, cfg.BroadcastName) == nil {
				cancelSession(errListingOff)
			}
		}()
	}

	// bridge.Listen (above) baked a snapshot of the MC multiplayer token into the signaling
	// websocket's Authorization header at dial time (see signaling/dial.go - the token is never
	// re-sent for the life of that connection). Xbox Live has been observed unilaterally closing
	// that websocket ~1h45m-3h into a session with "Signaling server instance is shutting down."
	// (confirmed 2026-08-20 across multiple sessions, run.log), which lines up with this token's
	// own ValidUntil rather than any fixed schedule - the wording is misleading, but the server
	// is just refusing to keep trusting a connection whose credential it has since expired.
	// Instead of waiting for that forced, disruptive close (which was also dropping in-flight
	// player ICE connections - see bridge/listener.go's 30s ConnContext comment), fetch the same
	// token bridge.Listen just obtained and proactively cancel sessionCtx a few minutes before it
	// lapses, so main's retry loop rebuilds the listener/session with a fresh token on our own
	// schedule instead of Microsoft's.
	if mcTok, tokErr := authSession.MCToken(sessionCtx); tokErr == nil {
		untilExpiry := time.Until(mcTok.ValidUntil)
		log.Info("mc token obtained for this session", "validUntil", mcTok.ValidUntil, "validFor", untilExpiry)
		const renewMargin = 5 * time.Minute
		renewIn := untilExpiry - renewMargin
		if renewIn < time.Minute {
			renewIn = time.Minute
		}
		// Debug-only override to force a near-immediate renewal for testing the reconnect
		// behavior live, without waiting ~4h for a real one. Unset in normal operation.
		if s := os.Getenv("BEACON_DEBUG_RENEW_SECONDS"); s != "" {
			if secs, err := strconv.Atoi(s); err == nil {
				renewIn = time.Duration(secs) * time.Second
				log.Warn("BEACON_DEBUG_RENEW_SECONDS override active", "renewIn", renewIn)
			}
		}
		go func() {
			select {
			case <-sessionCtx.Done():
			case <-time.After(renewIn):
				log.Info("proactively renewing session ahead of mc token expiry", "after", renewIn)
				cancelSession(errTokenRenewal)
			}
		}()
	} else {
		log.Warn("could not check mc token expiry for proactive renewal", "err", tokErr)
	}

	// Every member's nonce must be (re)generated whenever the session's member list changes -
	// see RefreshNonces' doc comment - or a newly joined player's connection info is never
	// properly authorized and their WebRTC/ICE handshake with us silently never completes, even
	// though the Xbox Live session document itself shows them as joined. This callback is how
	// the RTA websocket's session-change notifications (see rta.go) reach that refresh; it must
	// be re-armed every time runSession builds a new xblSession; a prior refactor moved session
	// setup into this function but dropped this registration, which was the actual regression.
	rta.OnSessionChanged = func() {
		for _, xs := range sessions.all() {
			if err := xs.RefreshNonces(sessionCtx); err != nil {
				if sessionCtx.Err() != nil {
					return // the session ended (left on /broadcast off, or rebuilt): nothing to refresh
				}
				log.Error("failed to refresh session nonces", "session", xs.SessionID(), "err", err)
			}
		}
		if cid, err := rta.ConnectionID(sessionCtx); err == nil {
			sessions.check(sessionCtx, cid)
		}
	}

	// If RTA reconnects mid-session (a drop that recovers on its own - see IsStale's doc
	// comment - not a full runSession rebuild), the websocket gets a brand new ConnectionId
	// from Xbox Live, but xblSession was constructed with the OLD one and never learns about
	// the change on its own. Every Update() PUT after that point would keep advertising a
	// connection ID Xbox Live no longer considers live, which read back as the session's owner
	// "not active" even though nothing else about the session was actually broken - see
	// Session.SetConnectionID's doc comment for the full incident this responds to (confirmed
	// 2026-08-23: RTA reconnected at 01:43:28, activity-handle-related calls started failing
	// with "the owner isn't active in the referenced session" one minute later, session PUTs
	// kept returning 200 throughout). Skip the very first callback firing (which just reports
	// the connectionID xblSession was already constructed with moments ago) by comparing
	// against the value runSession itself just read.
	initialConnectionID := connectionID
	rta.OnConnectionIDChanged = func(newConnectionID string) {
		if newConnectionID == initialConnectionID {
			return
		}
		for _, xs := range sessions.all() {
			xs.SetConnectionID(newConnectionID)
		}
		if err := updateAll(sessionCtx); err != nil {
			// go-xsapi's own reconcileSessionConnection (mpsd/subscription.go's
			// HandleSubscribe) treats a failed reconciliation PUT as fatal and closes the
			// session outright rather than leaving it in a half-reconciled state - do the
			// same here via cancelSession, which is exactly what the existing retry loop in
			// the caller (the switch on err in the outer for loop) already knows how to
			// rebuild from cleanly, the same path errTokenRenewal uses.
			log.Error("failed to push reconciled connection id after rta reconnect, rebuilding session", "err", err)
			cancelSession(fmt.Errorf("reconcile connection id: %w", err))
		} else {
			log.Info("reconciled session connection id after rta reconnect")
		}
	}

	// Presence must be (re-)established BEFORE requesting the session's activity handle, not
	// after. Presence is a separate Xbox Live API from the session directory (see Presence's doc
	// comment) - creating a session document does not itself mark the account "active", and
	// Create's own handle-creation step requires that the account already reads as active in
	// the session it's being asked to create a handle for. On a fresh process start this
	// ordering was harmless (nothing had presence yet either way), but on any rebuild - e.g. the
	// proactive token-renewal restart below - the PREVIOUS presence.Run's heartbeat loop was
	// tied to the sessionCtx that was just cancelled, so presence had already lapsed by the time
	// this new session tried to create a handle referencing it. Confirmed 2026-08-20: a 3h54m
	// outage (12:15:56-16:09:45, run.log) where every single "create handle" call failed with
	// "403: the owner isn't active in the referenced session" - and there is no successful
	// presence heartbeat logged anywhere in that entire window, only resuming once a manual
	// process restart re-ran presence.Run before the next Create attempt.
	presence := xbl.NewPresence(authSession, xuid, log)
	if err := presence.Run(sessionCtx); err != nil {
		return sessionID, netherNetID, fmt.Errorf("set xbox live presence: %w", err)
	}

	// Presence returning 200 does not mean the session directory can already see this account
	// as active - the two are separate Xbox Live services with their own propagation delay.
	// Confirmed 2026-08-21/22 (run.log): "xbox live presence set to active" logged, then 156ms
	// later "create handle: status 403: owner isn't active in the referenced session" - and
	// because main's retry loop rebuilds everything (new listener, new keypair, new presence
	// POST, new session) on every failure, it was racing against its own fix in a tight loop
	// (every 5-9s) for over 7 minutes straight (09:44:34-09:51:47), never giving presence time
	// to actually propagate, until it eventually hit Xbox Live's own token-refresh rate limit.
	// A short fixed wait here breaks that livelock by giving presence a real chance to land
	// before the next Create attempt, instead of the retry loop being the reason it never does.
	select {
	case <-sessionCtx.Done():
		return sessionID, netherNetID, context.Cause(sessionCtx)
	case <-time.After(3 * time.Second):
	}

	if err := xblSession.Create(sessionCtx); err != nil {
		return sessionID, netherNetID, fmt.Errorf("create xbox live session: %w", err)
	}
	log.Info("session is live - should now be visible on the friends tab", "sessionID", xblSession.SessionID())
	sessions.restore(sessionCtx, connectionID)

	// Invite-everyone-from-another-server feature (see invitewatcher.go for the full design and
	// the scraper (scraper/) for the other half). OFF BY DEFAULT - the controller starts stopped, and only
	// runs after an explicit "start" over the loopback HTTP control endpoint below. sessionCtx,
	// not ctx, bounds the loop's max lifetime - a session rebuild must stop it along with
	// everything else that references the old xblSession, since this XUID list belongs to the
	// specific session being recreated.
	//
	// The primary broadcast's controls are always there; an extra broadcast's only with
	// "invites": true. None in a process without a control port (a -login broadcaster).
	var inviter sessionInviter = sessions
	if pool := startSessionMembers(sessionCtx, cfg, xuid, sessions, log); pool != nil {
		inviter = pool
	}
	if controlSrv != nil && cfg.InvitesEnabled {
		inviteCtl := newInviteController(inviter, cfg.BroadcastName, log)
		friendsInviteCtl := newFriendsInviteController(authSession, inviter, log)
		adder := friendAdderFor(cfg.BroadcastName, authSession, xuid, log)
		controlSrv.setInvites(sessionCtx, cfg.BroadcastName, inviteRoutes(sessionCtx, ctx, inviteCtl, friendsInviteCtl, adder))
		// If invites were running when the previous session (or relay process) ended, carry on
		// with them on this one - see inviteStateFileFmt.
		inviteCtl.ResumeIfWanted(sessionCtx)
	}

	if debug {
		time.Sleep(3 * time.Second)
		checkOwnPresence(sessionCtx, authSession, xuid, log)
	}

	go func() {
		ticker := time.NewTicker(time.Duration(cfg.UpdateIntervalSeconds) * time.Second)
		defer ticker.Stop()
		// The real player count is polled on its own, faster ticker and pushed only when it
		// changes (see realPlayerPollInterval). A nil channel never fires, so with a fake count
		// this case is inert. Both run in this one goroutine, so session updates never overlap.
		var countTick <-chan time.Time
		if realCount {
			countTicker := time.NewTicker(realPlayerPollInterval)
			defer countTicker.Stop()
			countTick = countTicker.C
		}
		countFailing := false
		var shown int64
		if cfg.WorldPlayers != nil {
			shown = cfg.WorldPlayers.Load()
		}
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-live.poke:
				// /beacon reload changed this world's Friends-tab settings: show them now.
				if realCount && !worldCounted() {
					if _, err := refreshRealPlayers(sessionCtx, now()); err != nil {
						log.Warn("could not read the player count after a reload", "err", err)
					}
				}
				if cfg.WorldPlayers != nil {
					shown = cfg.WorldPlayers.Load()
				}
				log.Info("friends-tab settings reloaded, updating the session", "settings", live.settings())
				if err := updateAll(sessionCtx); err != nil {
					log.Error("failed to update session with the reloaded settings", "err", err)
				}
			case <-countTick:
				if worldCounted() {
					// Relay mode: the players who joined through this world, as the relay counts them.
					n := cfg.WorldPlayers.Load()
					if n == shown {
						continue
					}
					shown = n
					log.Info("players in this world changed, updating the Friends tab", "players", n, "advertised", advertisedPlayers(now()))
					if err := updateAll(sessionCtx); err != nil {
						log.Error("failed to update session with the new player count", "err", err)
					}
					continue
				}
				changed, err := refreshRealPlayers(sessionCtx, now())
				if err != nil {
					// Log the first failure and the recovery, not every 15s in between.
					if !countFailing {
						log.Warn("could not read the backend's player count; keeping the last one", "err", err)
					}
					countFailing = true
					continue
				}
				if countFailing {
					log.Info("reading the backend's player count again", "players", readPlayers(cfg).Load())
					countFailing = false
				}
				if !changed {
					continue
				}
				log.Info("backend player count changed, updating the Friends tab",
					"players", readPlayers(cfg).Load(), "advertised", advertisedPlayers(now()))
				if err := updateAll(sessionCtx); err != nil {
					log.Error("failed to update session with the new player count", "err", err)
				}
			case <-ticker.C:
				// worldInfo picks up fake_player_drift's next value
				if err := updateAll(sessionCtx); err != nil {
					log.Error("failed to update session", "err", err)
				}
				// Active health check, not just reacting to an explicit disconnect - mirrors
				// the real Xbox client's SessionManagerCore.checkConnection(), which polls its
				// RTA connection's health on every session-update tick rather than only
				// rebuilding when something else already noticed a failure. See IsStale's doc
				// comment for the silent-stall failure mode this catches that nothing else in
				// this codebase can detect on its own.
				if rta.IsStale(2 * time.Duration(cfg.UpdateIntervalSeconds) * time.Second) {
					rta.ForceReconnect("no RTA frames received within health-check window")
				}
			}
		}
	}()

	// ctx (the process-lifetime context from main, not sessionCtx) is passed as connCtx so that
	// already-accepted, already-playing connections survive a signaling-side session cycle -
	// see Serve's doc comment. Only the accept loop and signaling transports themselves are
	// torn down and rebuilt when sessionCtx ends; a healthy in-progress WebRTC transport for a
	// connected player has nothing to do with whether the signaling websocket that originally
	// negotiated it is still open.
	if !cfg.NoWorldJoinNonce {
		relayCfg.CheckNonce = sessions.hasNonce // a world join must have joined one of its sessions
	}
	err = ln.Serve(sessionCtx, processCtx, relayCfg)
	if errors.Is(context.Cause(sessionCtx), errTokenRenewal) {
		return sessionID, netherNetID, errTokenRenewal
	}
	if stopped := errors.Is(context.Cause(sessionCtx), errBroadcastStopped); stopped || errors.Is(context.Cause(sessionCtx), errListingOff) {
		// processCtx: a stopped broadcast's own ctx has ended, and it must still leave.
		leaveCtx, cancelLeave := context.WithTimeout(processCtx, 15*time.Second)
		for _, xs := range sessions.all() {
			if err := xs.Leave(leaveCtx); err != nil {
				log.Warn("could not leave the xbox live session - the world stays in the Friends tab until it times out", "session", xs.SessionID(), "err", err)
			} else {
				log.Info("left the xbox live session: the world is off the Friends tab", "session", xs.SessionID())
			}
		}
		rolloverIDs.Delete(cfg.BroadcastName) // off the Friends tab: the next listing starts with one session
		cancelLeave()
		if stopped {
			return sessionID, netherNetID, errBroadcastStopped
		}
		return sessionID, netherNetID, errListingOff
	}
	if errors.Is(err, context.Canceled) {
		return sessionID, netherNetID, nil
	}
	return sessionID, netherNetID, err
}

// directIPRelay marks the direct-IP door's config: its players typed the address, they did not join
// a world.
func directIPRelay(c bridge.Config) bridge.Config {
	c.World = "direct IP"
	c.DirectIP = true
	return c
}

// relayConfig builds the bridge configuration shared by both front doors. Both the Friends-tab
// listener and the direct-IP listener are served with the value this returns, deliberately: any
// difference between them would be a difference in how a player's identity reaches the backend,
// which is the exact problem this build exists to eliminate.
func relayConfig(cfg FileConfig, authSession *session.Session, allowXUID func(string) bool, friendActivity *friendactivity.Store, log *slog.Logger) bridge.Config {
	return bridge.Config{
		NetherNetIdentity:       identityCacheFor(authSession, log).Identity,
		BackendTransport:        cfg.BackendTransport,
		ServerAddress:           cfg.ServerAddress,
		NetherNetBackendAddress: cfg.NetherNetBackendAddress,
		DisableClientEncryption: cfg.DisableClientEncryption,
		NetherNetEncryption:     cfg.NetherNetEncryption,
		NetherNetUDPPort:        cfg.NetherNetUDPPort,
		NetherNetIPv6:           cfg.NetherNetIPv6,
		ForwardingSecret:        cfg.ForwardingSecret,
		ForwardingServer:        cfg.DefaultServer,
		FirstServer:             cfg.FirstServer,
		WorldPlayers:            cfg.WorldPlayers,
		AllowXUID:               allowXUID,
		OnJoin: func(xuid, name string) {
			friendActivity.RecordJoin(xuid, name)
			invitequeue.RecordAcceptIfInvited(xuid, name, log)
		},
		VerifyPlayerToken: bridge.SessionTokenVerifier(cmp.Or(loginVerifier, authSession)),
		Network:           network,
		Log:               log,
	}
}

// checkOwnPresence queries userpresence.xboxlive.com directly for this account's own presence
// document, as ground truth independent of any client-side Friends tab caching.
//
// Previously POSTed to profile.xboxlive.com/users/batch/profile/settings asking for
// "PresenceState"/"PresenceText" - that endpoint returns PROFILE fields (gamertag, gamerscore,
// avatar etc.), not presence state, and doesn't accept those setting names at all; it always
// returned 400 "the body of the request was invalid." Presence has its own separate service and
// read-back shape, matching what presence.go already POSTs to (userPresenceURLFmt) - GETting
// the same resource returns the real presence document Xbox Live has for this account.
func checkOwnPresence(ctx context.Context, authSession *session.Session, xuid string, log *slog.Logger) {
	tok, err := authSession.RequestXBLToken(ctx, "http://xboxlive.com")
	if err != nil {
		log.Warn("presence self-check: failed to get token", "err", err)
		return
	}
	url := fmt.Sprintf("https://userpresence.xboxlive.com/users/xuid(%s)", xuid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		log.Warn("presence self-check: build request failed", "err", err)
		return
	}
	tok.SetAuthHeader(req)
	req.Header.Set("x-xbl-contract-version", "3")
	req.Header.Set("Accept-Language", "en-US")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Warn("presence self-check: request failed", "err", err)
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	log.Info("presence self-check (ground truth from userpresence.xboxlive.com)", "status", resp.StatusCode, "body", string(body))
}

// tokenSource performs (or reloads a cached) Microsoft device-code login, printing the
// "go to microsoft.com/link and enter this code" instructions to stdout.
//
// file is the token cache (token.json for the primary broadcast, each extra broadcast's own
// token_file otherwise); label names the broadcast in the sign-in prompt.
func tokenSource(log *slog.Logger, file, label string) (oauth2.TokenSource, error) {
	cachePath := filepath.Join(".", file)

	if b, err := os.ReadFile(cachePath); err == nil {
		tok := new(oauth2.Token)
		if err := json.Unmarshal(b, tok); err == nil {
			src := deviceAuth.RefreshTokenSource(tok)
			if _, err := src.Token(); err == nil {
				return &cachingTokenSource{src: src, path: cachePath}, nil
			}
			log.Warn("cached token expired, need to sign in again")
		}
	}

	fmt.Printf("\nSign in with the Xbox account that will host the world (%s, saved to %s).\n"+
		"Use an account made for this: players see the world once they are its friends.\n", label, file)
	// The sign-in waits up to 15 minutes for the code to be entered; Ctrl+C must still stop Beacon.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	type result struct {
		tok *oauth2.Token
		err error
	}
	done := make(chan result, 1)
	go func() {
		tok, err := deviceAuth.RequestLiveTokenWriter(os.Stdout)
		done <- result{tok, err}
	}()
	var tok *oauth2.Token
	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("sign-in failed: %w", r.err)
		}
		tok = r.tok
	case <-ctx.Done():
		return nil, errors.New("sign-in cancelled")
	}
	fmt.Println("Signed in.")
	src := deviceAuth.RefreshTokenSource(tok)
	return &cachingTokenSource{src: src, path: cachePath}, nil
}

// cachingTokenSource writes the refreshed token back to disk on every successful refresh so
// re-runs don't require signing in again, matching NetherConnect's own token.json behaviour.
type cachingTokenSource struct {
	src  oauth2.TokenSource
	path string
}

func (c *cachingTokenSource) Token() (*oauth2.Token, error) {
	tok, err := c.src.Token()
	if err != nil {
		return nil, err
	}
	if b, err := json.Marshal(tok); err == nil {
		if err := atomicfile.WriteFile(c.path, b, 0600); err != nil {
			slog.Error("the refreshed sign-in could not be saved", "file", c.path, "err", err)
		}
	}
	return tok, nil
}

// backendIdentities holds the one bridge.IdentityCache of each account session, shared by every front door.
var backendIdentities sync.Map // *session.Session -> *bridge.IdentityCache

// identityCacheFor returns the identity cache of s, the account the relay connects to backends as.
func identityCacheFor(s *session.Session, log *slog.Logger) *bridge.IdentityCache {
	c, _ := backendIdentities.LoadOrStore(s, bridge.NewIdentityCache(s, log))
	return c.(*bridge.IdentityCache)
}

// withoutFirstServer is cfg for the direct-IP door: a Friends-tab world's own first server does not
// apply to players who join by address.
func withoutFirstServer(cfg FileConfig) FileConfig {
	cfg.FirstServer = ""
	return cfg
}
