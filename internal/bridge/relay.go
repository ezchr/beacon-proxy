// Package bridge implements the actual "no transfer, connect and stay" relay: it takes an
// inbound NetherNet (WebRTC) connection from a real player who joined via the Xbox Live
// session/Friends tab, and relays it directly into a locally-running backend server,
// forwarding the player's own originally-signed identity chain. This is the piece
// MCXboxBroadcast's RedirectPacketHandler deliberately does NOT do (it fakes a placeholder
// world and sends a TransferPacket elsewhere instead).
//
// The backend leg speaks one of two transports, chosen by Config.BackendTransport:
//
//   - "raknet" (default): a classic RakNet server such as Geyser. This is the original and
//     still the only configuration that has been running in production.
//   - "nethernet": a Bedrock Dedicated Server running with transport=nethernet, reached over
//     WebRTC via the HTTP signaling endpoints in nnendpoint.go. This makes the relay
//     NetherNet on both legs, with no RakNet anywhere in the path.
//
// The client-facing leg is always NetherNet either way; only the backend leg changes.
package bridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"github.com/sandertv/gophertunnel/minecraft"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/go-raknet"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Backend transport names accepted in Config.BackendTransport and the config file.
const (
	TransportRakNet    = "raknet"
	TransportNetherNet = "nethernet"
	// TransportTCP reaches a backend on the same machine over gophertunnel's TCP network: packet
	// batches over a TCP stream instead of RakNet, which saves the work RakNet does for lossy links.
	// The backend must listen on it (Dragonfly: Network.Transport "tcp").
	TransportTCP = "tcp"

	// TransportNetherNetNoRelay keeps the Xbox Live session and its signaling here but takes this
	// process out of the data path entirely: offers are forwarded to the backend's own HTTP
	// signaling endpoint so the player's client and the backend negotiate WebRTC directly. See
	// norelay.go. Nothing in this file runs in that mode - there is no backend leg to dial and no
	// login to forward, because the backend receives the player's own unmodified login instead.
	TransportNetherNetNoRelay = "nethernet-norelay"
)

// backendDialTimeout bounds a single backend dial attempt. RakNet's own Dial has an internal
// timeout, but a NetherNet dial can otherwise sit in ICE negotiation indefinitely - a player
// waiting on a dead backend should get a clear disconnect rather than an endless loading screen.
const backendDialTimeout = 30 * time.Second

// Config holds everything the relay needs to know about the local backend server and access
// policy for incoming connections.
type Config struct {
	// BackendTransport selects how the backend is reached: TransportRakNet (the default when
	// empty) or TransportNetherNet.
	BackendTransport string

	// WorldPlayers, when set, counts the players on the relay who joined through this Friends-tab
	// world (one counter per world): it is the player count the world shows.
	WorldPlayers *atomic.Int64
	// World names the way players of this config came in, for plugins: the Friends-tab world's host
	// account, or "direct IP".
	World string
	// DirectIP marks the direct-IP door's connections: players who typed the address, not ones joining
	// a world from the Friends tab or an invite.
	DirectIP bool
	// CheckNonce, when set, is asked about every login that joins a world from the Friends tab or an
	// invite: whether one of the world's sessions issued the login's nonce to that account. A game
	// gets its nonce by joining the session, which Xbox allows only to accounts a member follows; a
	// login without one connected with a world's connection ID it read some other way, and is refused,
	// as a Minecraft host refuses it. nil: no check (the direct-IP door, or world-join-nonce = false).
	CheckNonce func(xuid, nonce string) bool

	// ServerAddress is host:port of the backend's RakNet listener, e.g. "127.0.0.1:19132".
	// Used only when BackendTransport is RakNet. That listener MUST have encryption disabled -
	// see the ForwardLogin doc comment in proxy/dial.go for why.
	ServerAddress string
	// BackendNoEncryption and BackendNoCompression ask a TCP backend for a plain link (see
	// ServerConfig.NoEncryption).
	BackendNoEncryption, BackendNoCompression bool

	// NetherNetBackendAddress is the base URL of the backend's NetherNet HTTP signaling
	// endpoint, e.g. "http://127.0.0.1:19134". Used only when BackendTransport is NetherNet.
	// This is the backend's TCP server-port, which is where a BDS running transport=nethernet
	// serves /v1/join - not the UDP LAN-discovery port, which BDS does not use for this.
	NetherNetBackendAddress string

	// NetherNetIdentity, when non-nil, is called to mint the client identity presented to the
	// backend on each NetherNet dial. Required when BackendTransport is NetherNet: a Bedrock
	// Dedicated Server rejects an anonymous peer. See NewClientIdentity.
	NetherNetIdentity func(ctx context.Context) (*nethernet.Identity, error)

	// DisableClientEncryption skips the encryption handshake with joining players. Leave it off:
	// that handshake is what stops a copied login token from being replayed to join as someone
	// else (see proxy.ProxyConn.SetClientEncryption). It exists only as a quick way back if a
	// client version ever refuses the handshake.
	DisableClientEncryption bool

	// NetherNetEncryption runs the encryption handshake on NetherNet player connections even when
	// the connection proved the login's key. Off (the default), they skip it as Hive's servers do:
	// DTLS already encrypts the link, and the login must carry the key the connection proved.
	NetherNetEncryption bool

	// NetherNetUDPPort is the one UDP port all NetherNet player connections share (0: a random
	// port per connection). NetherNetIPv6 also offers IPv6 candidates; by default only IPv4.
	NetherNetUDPPort int
	NetherNetIPv6    bool

	// ForwardingSecret, when set, signs a Beacon forwarding claim into each backend login (see
	// proxy/forwarding.go), naming the backend ForwardingServer.
	ForwardingSecret []byte
	ForwardingServer string

	// AllowXUID, if non-nil, is consulted for every connecting player; return false to reject.
	// Leave nil to allow any XUID that passed real Xbox Live authentication to join, which is
	// the whole point of this bridge versus a self-only tool like NetherConnect.
	AllowXUID func(xuid string) bool

	// VerifyPlayerToken verifies a client identity token was issued by Minecraft's authorization
	// service and returns who it names. Used only in TransportNetherNetNoRelay, where no login
	// passes through this process to learn the XUID from: AllowXUID and OnJoin are applied to the
	// identity in the player's SDP offer instead, and only once it verifies. See
	// norelay_identity.go and SessionTokenVerifier.
	VerifyPlayerToken func(ctx context.Context, token string) (PlayerToken, error)

	// OnJoin, if non-nil, is called once a player has actually been handed into the real backend
	// - after AllowXUID has passed and the backend login has succeeded, not merely on Xbox Live
	// authentication. Intended for friendactivity.Store.RecordJoin, so pruneinactive can later
	// tell a friend who genuinely never plays from one who simply has not connected recently.
	OnJoin func(xuid, displayName string)

	// Network, when set, makes the relay a network proxy: players can be moved between its servers
	// without leaving (see network.go). BackendTransport and the backend addresses are then unused.
	Network *Network

	// FirstServer, with a Network, is the server players joining through this listener land on
	// first, ahead of the network's join order. Unknown or unsuitable: the join order as usual.
	FirstServer string
	// FirstServerFunc, when set, gives FirstServer at each join instead, so it can change while
	// the listener runs (/beacon reload).
	FirstServerFunc func() string
	// OnlyAllowedFunc, when set and true at a join, refuses a player the first server's allowed
	// list leaves out (OnlyAllowedMessage) instead of sending them on to another server.
	OnlyAllowedFunc func() bool

	Log *slog.Logger
}

// backendConn is what a dialed backend looks like to the relay, and is deliberately the same
// method set proxy.NewProxyConn requires. Both *raknet.Conn and *nethernet.Conn satisfy it, which
// is what lets the transport be swapped without the proxy layer knowing or caring.
type backendConn interface {
	net.Conn
	ReadPacket() ([]byte, error)
}

// HandleConn processes a single inbound NetherNet connection end-to-end: reads and validates
// the real player's login, dials the backend, forwards the real identity, then pumps packets both
// directions until either side disconnects. Call this in its own goroutine per accepted
// connection - see Listener.Accept in listener.go.
func HandleConn(ctx context.Context, conn *nethernet.Conn, cfg Config) {
	if cfg.Network != nil {
		HandleNetworkConn(ctx, conn, cfg)
		return
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	defer conn.Close()
	// One address's connections that have not logged in yet are capped (sessions-per-ip) before
	// anything is read from them.
	releasePending, ok := holdPending(conn.RemoteAddr())
	if !ok {
		refusePending(log, conn)
		return
	}
	defer releasePending()

	clientPipe, handed := handOver(ctx, conn, cfg, releasePending, log)
	if handed {
		return
	}
	clientConn := proxy.NewProxyConn(clientPipe, true)
	clientConn.SetAuthEnabled(true) // reject anyone not genuinely Xbox Live authenticated
	clientConn.SetClientEncryption(!cfg.DisableClientEncryption)
	clientConn.SetSkipEncryptionOnSecureTransport(!cfg.NetherNetEncryption)

	loginErr := clientConn.ReadLoop()
	releasePending()
	if err := loginErr; err != nil {
		logRefusedLogin(log, clientConn, conn.RemoteAddr().String(), err)
		_ = clientConn.WritePacket(&packet.Disconnect{Message: "Error: " + err.Error()})
		time.Sleep(time.Second)
		return
	}

	identity := clientConn.IdentityData()
	if identity.XUID == "" {
		// ReadLoop only returns without an error once an authenticated login is done, so this is
		// a guard against that ever regressing, not an expected path.
		log.Warn("client finished login without an authenticated identity - dropping it")
		return
	}
	if cfg.AllowXUID != nil && !cfg.AllowXUID(identity.XUID) {
		log.Warn("rejected connection from disallowed xuid", "xuid", identity.XUID, "displayName", identity.DisplayName)
		_ = clientConn.WritePacket(&packet.Disconnect{Message: "You are not allowed to join this server."})
		time.Sleep(time.Second)
		return
	}
	log.Info("player authenticated via xbox live", "displayName", identity.DisplayName, "xuid", identity.XUID, "serverAddress", clientConn.ClientData().ServerAddress)
	logLoginSize(log, clientConn.RawLoginPacket(), clientConn.ClientData())
	details := newLoginDetails(nil, cfg, identity, clientConn.ClientData(), clientConn.RawLoginPacket(), clientConn.Protocol(), conn, nil)
	if msg, refused := checkLogin(details); refused {
		log.Info("join refused by a plugin's login check", "message", msg)
		refuseClient(clientConn, msg)
		return
	}
	if !worldNonceOK(cfg, identity.XUID, identity.DisplayName, clientConn.ClientData(), conn.RemoteAddr().String(), log) {
		loginRefused(details, "world nonce refused")
		_ = clientConn.WritePacket(&packet.Disconnect{Message: nonceRefusal})
		time.Sleep(time.Second)
		return
	}
	if !libraryLoginOK(identity, clientConn.ClientData(), conn.RemoteAddr(), !cfg.DirectIP, log) {
		loginRefused(details, "a client library's default login")
		_ = clientConn.WritePacket(&packet.Disconnect{Message: libraryRefusal})
		time.Sleep(time.Second)
		return
	}

	// The backend only gets the relay's re-signed login, which GeyserMC's skin API refuses.
	uploadSkin(clientConn.RawLoginPacket(), log)

	// Make this connection's real NetherNet round-trip time queryable by XUID over the
	// loopback ping API for the whole lifetime of the relay, not just from here to the backend.
	pingEntry := registerPing(identity.XUID, conn)
	defer unregisterPing(identity.XUID, pingEntry)

	backend, transportKey, err := dialBackend(ctx, cfg, log)
	if err != nil {
		log.Error("failed to dial backend", "transport", backendTransportName(cfg), "err", err)
		_ = clientConn.WritePacket(&packet.Disconnect{Message: "Error: could not reach the server, try again shortly."})
		time.Sleep(time.Second)
		return
	}
	defer backend.Close()

	// Fills in the second half of /ping's round trip (see bridge/pingserver.go) - until now the
	// ping API only ever measured the client leg (this VPS to the real player's device), quietly
	// leaving out the relay-to-backend leg entirely. Harmless to skip when backend doesn't
	// implement latencyReporter (shouldn't happen - both raknet.Conn and nethernet.Conn do), in
	// which case /ping just falls back to reporting the client leg alone, same as before this.
	if reporter, ok := backend.(latencyReporter); ok {
		registerBackendPing(identity.XUID, reporter)
	}

	// Forward the player's already-verified identity to the backend under a relay-owned keypair.
	// See ForwardIdentity's doc comment for why the original signed chain can't be forwarded, and
	// for why transportKey (non-nil only for a NetherNet backend) must be reused here rather than
	// letting ForwardIdentity mint an unrelated one.
	serverConn := proxy.NewProxyConn(backend, false)
	if cfg.ForwardingSecret != nil {
		serverConn.SetForwarding(&proxy.Forwarding{Secret: cfg.ForwardingSecret, Server: cfg.ForwardingServer, PlayerAddr: conn.RemoteAddr().String()})
	}
	if err := serverConn.ForwardIdentity(clientConn.Protocol(), identity, clientConn.ClientData(), transportKey); err != nil {
		log.Error("failed to log in to backend", "transport", backendTransportName(cfg), "err", err)
		_ = clientConn.WritePacket(&packet.Disconnect{Message: "Error: failed to join world: " + err.Error()})
		time.Sleep(time.Second)
		return
	}
	// backendEncrypted is logged because it decides whether this relay could forward players'
	// genuine signed login chains instead of re-signing them - see ProxyConn.EncryptionEnabled.
	// If it is false, the backend is not running a Minecraft-level encryption handshake, and
	// forwarding the real chain (giving BDS a real XUID, and with it working ops and bans)
	// becomes possible.
	log.Info("relaying player into backend",
		"transport", backendTransportName(cfg), "displayName", identity.DisplayName, "xuid", identity.XUID,
		"backendEncrypted", serverConn.EncryptionEnabled())
	if cfg.OnJoin != nil {
		cfg.OnJoin(identity.XUID, identity.DisplayName)
	}

	errCh := make(chan error, 2)
	go pump("client->backend", clientConn, serverConn, errCh)
	go pump("backend->client", serverConn, clientConn, errCh)

	// A "client->backend: read: ... SCTP transport closed" reason here is not a fault - it is
	// simply what a normal client disconnect looks like at this transport layer. The player's own
	// NetherNet (WebRTC) connection closing its SCTP association cleanly (nil underlying error) is
	// exactly what happens when they leave the world or close the game, same as an ordinary RakNet
	// disconnect on any other relay. Confirmed 2026-09-16 by checking session durations across many
	// real players (ranging from ~11s to a few minutes, no fixed length, no ICE/DTLS failure logged
	// beforehand) - there is no accompanying backend-side or transport-fault signal, just a player
	// leaving. Investigate further only if this instead correlates with players being unable to
	// stay connected at all (e.g. every session capped at some suspiciously fixed duration).
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			log.Info("relay ended", "displayName", identity.DisplayName, "reason", err)
		}
	case <-ctx.Done():
	}
}

// backendTransportName reports the effective transport for logging, resolving the empty default.
func backendTransportName(cfg Config) string {
	if t := strings.ToLower(strings.TrimSpace(cfg.BackendTransport)); t != "" {
		return t
	}
	return TransportRakNet
}

// BackendSpeaksNetherNet reports whether the backend is reached over NetherNet HTTP signaling at
// NetherNetBackendAddress, which is true of both NetherNet modes. Callers that only need to know
// whether the backend has a /v1/join endpoint should use this rather than comparing the name.
func BackendSpeaksNetherNet(cfg Config) bool {
	switch backendTransportName(cfg) {
	case TransportNetherNet, TransportNetherNetNoRelay:
		return true
	default:
		return false
	}
}

// BackendBypassesRelay reports whether players negotiate straight to the backend rather than
// through this process. See norelay.go.
func BackendBypassesRelay(cfg Config) bool {
	return backendTransportName(cfg) == TransportNetherNetNoRelay
}

// dialBackend opens the backend leg using whichever transport is configured.
// dialBackend opens the backend leg and, for a NetherNet backend, also returns the private key
// used for that connection's transport identity assertion - the caller (HandleConn) must sign the
// Minecraft login with this same key, not a fresh one. See ForwardIdentity's doc comment for why.
// Always nil for a RakNet backend, which has no such binding.
func dialBackend(ctx context.Context, cfg Config, log *slog.Logger) (backendConn, *ecdsa.PrivateKey, error) {
	switch name := backendTransportName(cfg); name {
	case TransportRakNet:
		conn, err := raknet.Dial(cfg.ServerAddress)
		if err != nil {
			return nil, nil, fmt.Errorf("dial raknet backend %s: %w", cfg.ServerAddress, err)
		}
		return conn, nil, nil
	case TransportNetherNet:
		dialCtx, cancel := context.WithTimeout(ctx, backendDialTimeout)
		defer cancel()

		var identity *nethernet.Identity
		if cfg.NetherNetIdentity != nil {
			var err error
			if identity, err = cfg.NetherNetIdentity(dialCtx); err != nil {
				return nil, nil, fmt.Errorf("mint client identity for backend: %w", err)
			}
		}
		conn, err := DialNetherNetBackend(dialCtx, cfg.NetherNetBackendAddress, identity, log)
		if err != nil {
			return nil, nil, err
		}
		var transportKey *ecdsa.PrivateKey
		if identity != nil {
			transportKey = identity.PrivateKey
		}
		return conn, transportKey, nil
	case TransportTCP:
		dialCtx, cancel := context.WithTimeout(ctx, backendDialTimeout)
		defer cancel()
		c, err := minecraft.TCP{NoEncryption: cfg.BackendNoEncryption, NoCompression: cfg.BackendNoCompression}.DialContext(dialCtx, cfg.ServerAddress)
		if err != nil {
			return nil, nil, fmt.Errorf("dial tcp backend %s: %w", cfg.ServerAddress, err)
		}
		return watchTCPBackend(c.(backendConn), cfg.ServerAddress, log), nil, nil
	case TransportNetherNetNoRelay:
		// HandleConn is never reached in this mode: signalBroker hands the negotiation to the
		// backend and no connection is ever accepted here to be relayed.
		return nil, nil, fmt.Errorf("backend transport %q does not dial a backend leg", name)
	default:
		return nil, nil, fmt.Errorf("unknown backend transport %q (want %q, %q, %q or %q)",
			name, TransportRakNet, TransportTCP, TransportNetherNet, TransportNetherNetNoRelay)
	}
}

// GameTransport reports whether t reaches a server at a plain game address (host:port) rather than
// through NetherNet signaling: RakNet or TCP.
func GameTransport(t string) bool {
	t = strings.ToLower(strings.TrimSpace(t))
	return t == TransportRakNet || t == TransportTCP
}

// pingGameServer pings a server reached over RakNet or TCP and returns its pong data.
func pingGameServer(ctx context.Context, transport, address string) ([]byte, error) {
	if strings.EqualFold(transport, TransportTCP) {
		return minecraft.TCP{}.PingContext(ctx, address)
	}
	return raknet.PingContext(ctx, address)
}

// NormalizeNetherNetAddress accepts either a full base URL ("http://127.0.0.1:19134") or a bare
// host:port ("127.0.0.1:19134") and returns a base URL suitable for HTTP signaling.
//
// A bare host:port is assumed to be plain HTTP. That is correct for the loopback backends this
// relay is built for; a remote backend behind TLS should be given an explicit https:// URL.
//
// The port is required and not defaulted, because the signaling client rejects a URL without one
// and a silent guess here would turn a config typo into an obscure dial failure later.
func NormalizeNetherNetAddress(address string) (string, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return "", errors.New("nethernet backend address is empty - set nethernet_backend_address in config.json")
	}
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	address = strings.TrimSuffix(address, "/")

	u, err := url.Parse(address)
	if err != nil {
		return "", fmt.Errorf("parse nethernet backend address %q: %w", address, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("nethernet backend address must be http or https, got %q", u.Scheme)
	}
	if u.Port() == "" {
		return "", fmt.Errorf("nethernet backend address %q must include a port (e.g. %s:19134)", address, address)
	}
	if u.Path != "" {
		return "", fmt.Errorf("nethernet backend address %q must not include a path", address)
	}
	return u.String(), nil
}

type packetReadWriter interface {
	ReadPackets() ([][]byte, error)
	WritePackets([][]byte) error
}

func pump(direction string, from, to packetReadWriter, errCh chan<- error) {
	for {
		pks, err := from.ReadPackets()
		if err != nil {
			errCh <- fmt.Errorf("%s: read: %w", direction, err)
			return
		}
		if err := to.WritePackets(pks); err != nil {
			errCh <- fmt.Errorf("%s: write: %w", direction, err)
			return
		}
	}
}
