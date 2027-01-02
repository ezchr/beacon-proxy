package bridge

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/go-raknet"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Players of a game version Beacon doesn't speak go to the plugin that takes them (versions.take,
// docs/plugins.md) instead of being turned away. The plugin gets their connection as it arrives,
// before anything was answered: it does the login itself, translates, and brings them back in as
// players of its own (player.open). Beacon only carries the batches.

// OtherVersion is a connection handed to a plugin.
type OtherVersion struct {
	Protocol int32
	// Origin is what Beacon knows of the connection, for when the player comes back (player.open).
	Origin *Origin
	Address  string // the player's ip, as ip:0; or what the connection calls itself
	// Key is the key the connection proved (base64 DER), empty if it proved none. The login must
	// carry the same one, or it was copied from someone else: the plugin checks, as Beacon would.
	Key string
	// RakNet: the game came over RakNet, where batches start with their header and the login's
	// encryption is what ties it to the connection.
	RakNet bool
	// Conn carries the game's batches: each Read of a batch with ReadPacket, each Write one batch.
	Conn LocalBatches
}

// Origin is where a handed-over player really connected: when the plugin brings them back they are
// checked as the Bedrock player they are (datacenter block, per-address limits, Friends join,
// library login), not trusted as a plugin's player is.
type Origin struct {
	addr net.Addr
	door Config
	ping func() time.Duration
}

// Ping is the round trip of the game's own connection, 0 when it can't tell.
func (o *Origin) Ping() time.Duration {
	if o.ping == nil {
		return 0
	}
	return o.ping()
}

// LocalBatches is a player's connection as whole batches.
type LocalBatches interface {
	net.Conn
	ReadPacket() ([]byte, error)
}

// OtherVersionTaker serves a handed-over connection until it ends. It reports false if it could not
// take it, before reading from it.
type OtherVersionTaker func(context.Context, OtherVersion) bool

var otherVersions atomic.Pointer[func() OtherVersionTaker]

// SetOtherVersions sets where connections of other versions go: taker returns nil while no plugin
// takes them.
func SetOtherVersions(taker func() OtherVersionTaker) { otherVersions.Store(&taker) }

func otherVersionTaker() OtherVersionTaker {
	if f := otherVersions.Load(); f != nil {
		return (*f)()
	}
	return nil
}

// OtherVersionsTaken reports whether a plugin takes players of other versions.
func OtherVersionsTaken() bool { return otherVersionTaker() != nil }

// loginTime is how long a handed-over connection still counts as one that has not logged in
// (sessions-per-ip). The plugin does the login, so Beacon can't see it finish.
const loginTime = 20 * time.Second

// handOver looks at a new client's first batch and, if a plugin takes its version, gives the plugin
// the whole connection and serves it to its end (true). Otherwise the connection comes back with
// that batch still to be read, and everything else it can do.
func handOver(ctx context.Context, conn backendConn, door Config, release func(), log *slog.Logger) (backendConn, bool) {
	// A NetherNet connection with no identity is an old game's, or nothing Beacon lets in: the
	// identity is what ties a login to its connection. Over RakNet the game's encryption does.
	nc, isNetherNet := conn.(*nethernet.Conn)
	anonymous := isNetherNet && nc.PublicKey() == nil
	take := otherVersionTaker()
	if take == nil {
		if anonymous {
			refuseAnonymous(nc, log)
			return nil, true
		}
		return conn, false
	}
	first, handed := offer(ctx, conn, take, door, release, log)
	if handed {
		return nil, true
	}
	if anonymous {
		refuseAnonymous(nc, log)
		return nil, true
	}
	switch c := conn.(type) {
	case *nethernet.Conn:
		return &replayConn{Conn: c, first: first}, false
	case *raknet.Conn:
		return &replayRakNet{Conn: c, first: first}, false
	}
	return &replayBatches{LocalBatches: conn, first: first}, false
}

func refuseAnonymous(conn *nethernet.Conn, log *slog.Logger) {
	log.Info("connection without an identity refused", "address", conn.RemoteAddr().String())
	_ = conn.Close()
}

// offer reads the first batch and hands the connection to take if it is of a version Beacon
// doesn't speak. It returns the batch it read, nil if reading failed (the next read fails too).
func offer(ctx context.Context, conn LocalBatches, take OtherVersionTaker, door Config, release func(), log *slog.Logger) ([]byte, bool) {
	first, err := conn.ReadPacket()
	if err != nil {
		return nil, false
	}
	version, ok := clientVersion(first)
	if !ok || proxy.Supported(version) {
		return first, false
	}
	log.Info("player of another version, handing them to a plugin", "protocol", version, "address", conn.RemoteAddr().String())
	address := conn.RemoteAddr().String()
	if ip, _ := remoteIP(conn.RemoteAddr()); ip != nil {
		address = net.JoinHostPort(ip.String(), "0")
	}
	timer := time.AfterFunc(loginTime, release)
	defer timer.Stop()
	key := ""
	if c, ok := conn.(interface{ PublicKey() *ecdsa.PublicKey }); ok && c.PublicKey() != nil {
		if der, err := x509.MarshalPKIXPublicKey(c.PublicKey()); err == nil {
			key = base64.StdEncoding.EncodeToString(der)
		}
	}
	origin := &Origin{addr: conn.RemoteAddr(), door: door}
	_, overRakNet := conn.(*raknet.Conn)
	if l, ok := conn.(latencyReporter); ok {
		origin.ping = func() time.Duration { return clientRoundTrip(l) }
	}
	return first, take(ctx, OtherVersion{Protocol: version, Origin: origin, Address: address, Key: key, RakNet: overRakNet, Conn: &replayBatches{LocalBatches: conn, first: first}})
}

// clientVersion reads the protocol from a client's first batch: RequestNetworkSettings, or the
// Login that versions before it began with. Nothing is compressed or encrypted yet.
func clientVersion(batch []byte) (int32, bool) {
	if len(batch) > 0 && batch[0] == 0xfe {
		batch = batch[1:]
	}
	length, n := binary.Uvarint(batch)
	if n <= 0 || length > uint64(len(batch)-n) {
		return 0, false
	}
	pk := batch[n : n+int(length)]
	header, n := binary.Uvarint(pk)
	if n <= 0 || len(pk) < n+4 {
		return 0, false
	}
	if id := uint32(header) & 0x3ff; id != packet.IDRequestNetworkSettings && id != packet.IDLogin {
		return 0, false
	}
	return int32(binary.BigEndian.Uint32(pk[n:])), true
}

// replayConn is the client's connection with the batch offer read given once more. It embeds the
// connection itself: the login's key check and the ping ask it what it can do (icertt.go unwraps
// it).
type replayConn struct {
	*nethernet.Conn
	first []byte
}

func (c *replayConn) ReadPacket() ([]byte, error) {
	if b := c.first; b != nil {
		c.first = nil
		return b, nil
	}
	return c.Conn.ReadPacket()
}

// replayRakNet is replayConn for a RakNet connection.
type replayRakNet struct {
	*raknet.Conn
	first []byte
}

func (c *replayRakNet) ReadPacket() ([]byte, error) {
	if b := c.first; b != nil {
		c.first = nil
		return b, nil
	}
	return c.Conn.ReadPacket()
}

// replayBatches is the same for the plugin.
type replayBatches struct {
	LocalBatches
	first []byte
}

func (c *replayBatches) ReadPacket() ([]byte, error) {
	if b := c.first; b != nil {
		c.first = nil
		return b, nil
	}
	return c.LocalBatches.ReadPacket()
}
