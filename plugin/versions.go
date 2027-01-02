package plugin

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/netip"
	"sync"
	"time"
)

// VersionListener gives the players of game versions Beacon doesn't speak. Each connection is the
// player's own, before anything was answered: do the whole login on it, translate, and bring the
// player back in with OpenPlayer, with their RemoteAddr as PlayerLogin.From.
//
// It is a listener gophertunnel can use as it is: register a network whose Listen returns it, and
// listen on that network with the old versions in ListenConfig.AcceptedProtocols. Leave Xbox Live
// authentication on: Beacon has not looked at these players' logins.
type VersionListener struct {
	b     *Beacon
	conns chan *VersionConn
	done  chan struct{}
	once  sync.Once
}

// TakeOtherVersions asks Beacon for the players of other versions (permission sign-logins), who
// are otherwise told their game is outdated. Call it once.
func (b *Beacon) TakeOtherVersions() (*VersionListener, error) {
	l := &VersionListener{b: b, conns: make(chan *VersionConn, 64), done: make(chan struct{})}
	b.mu.Lock()
	b.versions = l
	b.mu.Unlock()
	if err := b.do("versions.take", map[string]any{}, nil); err != nil {
		return nil, err
	}
	return l, nil
}

// Accept waits for the next such player; the connection is a *VersionConn.
func (l *VersionListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
	case <-l.b.Context.Done():
	}
	return nil, net.ErrClosed
}

// Close stops taking players: Beacon is not answered any more, and turns them away itself.
func (l *VersionListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr, ID and PongData are what gophertunnel asks of a listener.
func (l *VersionListener) Addr() net.Addr  { return &net.TCPAddr{} }
func (l *VersionListener) ID() int64       { return 1 }
func (l *VersionListener) PongData([]byte) {}

// VersionConn is such a player's connection. Each ReadPacket is one batch of the game, each Write
// one batch to it, as the game sends them: compressed once the login has said so.
type VersionConn struct {
	*PlayerConn
	// Protocol is the game version the player's first message named.
	Protocol int32
	remote   *playerAddr
	key      *ecdsa.PublicKey
	raknet   bool
}

// playerAddr is a handed-over player's address. It remembers which connection it was, and
// gophertunnel hands it on as its connection's RemoteAddr.
type playerAddr struct {
	net.TCPAddr
	incoming string
}

// RemoteAddr is the player's address: pass it as PlayerLogin.From when bringing them back.
func (c *VersionConn) RemoteAddr() net.Addr { return c.remote }

// PublicKey is the key the player's connection proved, nil if none: a login with another one was
// copied. gophertunnel's listener checks it.
func (c *VersionConn) PublicKey() *ecdsa.PublicKey { return c.key }

// DisableEncryption: over NetherNet a game does not use the game's encryption, whatever its
// version (one without an identity answers the handshake unencrypted). Over RakNet it must: it is
// all that shows the login is the player's own.
func (c *VersionConn) DisableEncryption() bool { return !c.raknet }

// BatchHeader is what a batch starts with: over RakNet the game's own, over NetherNet nothing.
func (c *VersionConn) BatchHeader() []byte {
	if c.raknet {
		return []byte{0xfe}
	}
	return nil
}

// DisableCompression: this is the real game, which takes compression as usual.
func (c *VersionConn) DisableCompression() bool { return false }

type incomingPlayer struct {
	Connection string `json:"connection"`
	Protocol   int32  `json:"protocol"`
	Address    string `json:"address"`
	Key        string `json:"key"`
	RakNet     bool   `json:"raknet"`
}

func (b *Beacon) incoming(params json.RawMessage) any {
	var a incomingPlayer
	b.mu.Lock()
	l := b.versions
	b.mu.Unlock()
	if l != nil && json.Unmarshal(params, &a) == nil {
		go l.open(a) // events come one after the other: not in their way
	}
	return struct{}{}
}

// open opens the connection for a player Beacon announced.
func (l *VersionListener) open(a incomingPlayer) {
	select {
	case <-l.done:
		return
	default:
	}
	ctx, cancel := context.WithTimeout(l.b.Context, 10*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", l.b.addr)
	if err != nil {
		l.b.Log.Warn("could not take a player", "err", err)
		return
	}
	pc := &PlayerConn{Conn: c, b: l.b, r: bufio.NewReaderSize(c, 64<<10)}
	raw, _ := json.Marshal(map[string]any{"secret": l.b.secret, "connection": a.Connection})
	line, _ := json.Marshal(message{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "versions.accept", Params: raw})
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	var m message
	if _, err = c.Write(append(line, '\n')); err == nil {
		if line, err = pc.r.ReadBytes('\n'); err == nil {
			if err = json.Unmarshal(line, &m); err == nil && m.Error != nil {
				err = m.Error
			}
		}
	}
	if err != nil {
		_ = pc.Close()
		l.b.Log.Warn("could not take a player", "err", err)
		return
	}
	_ = c.SetDeadline(time.Time{})
	vc := &VersionConn{PlayerConn: pc, Protocol: a.Protocol, remote: &playerAddr{incoming: a.Connection}, raknet: a.RakNet}
	if ap, err := netip.ParseAddrPort(a.Address); err == nil {
		vc.remote.TCPAddr = *net.TCPAddrFromAddrPort(ap)
	}
	if der, err := base64.StdEncoding.DecodeString(a.Key); err == nil && len(der) > 0 {
		if k, err := x509.ParsePKIXPublicKey(der); err == nil {
			vc.key, _ = k.(*ecdsa.PublicKey)
		}
	}
	select {
	case l.conns <- vc:
	case <-l.done:
		_ = vc.Close()
	default:
		_ = vc.Close() // nobody is accepting
	}
}
