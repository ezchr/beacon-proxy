package bridge

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// LocalConn is a player's connection made on this machine by a plugin
// (player.open, docs/plugins.md). The relay serves it as a
// Bedrock player's (HandleLocal). Each Write is one packet batch and each ReadPacket returns one.
type LocalConn interface {
	net.Conn
	ReadPacket() ([]byte, error)
	// InProcess is true: the login is trusted without Xbox Live (proxy.InProcess).
	InProcess() bool
	LocalPlayer() *LocalPlayer
}

// LocalPlayer is what the maker of a LocalConn says about the player behind it.
type LocalPlayer struct {
	// Server is the server the player asked for, "" for the usual join order.
	Server string
	// Name and Address are the player's name and where they connected from (ip:port).
	Name, Address string
	// Edition is the game the player really plays: "java" unless said otherwise.
	Edition string
	// Plugin is the plugin that opened the connection.
	Plugin string
	// Origin, when set, is a player of another game version coming back translated (otherversions.go).
	Origin *Origin
	// JavaProxied: the player came through a Java proxy (Velocity forwarding), which answers
	// /server, /send and /glist itself and checks bans and mutes itself.
	JavaProxied bool
	// JavaTransfer, when set, sends the player to a Java server (host:port) with a Java transfer:
	// for servers that speak Java themselves (java-native).
	JavaTransfer func(address string) error
	// Ping, when set, is the player's round trip to whoever made the connection, 0 while not
	// measured: the connection itself never leaves this machine.
	Ping func() time.Duration
}

// maxLocalBatch is the largest batch a LocalConn over a socket may carry.
const maxLocalBatch = 16 << 20

// socketConn is a LocalConn over a stream: each batch is its length (4 bytes, big endian) and its
// bytes.
type socketConn struct {
	net.Conn
	r       *bufio.Reader
	p       *LocalPlayer
	remote  net.Addr
	wmu     sync.Mutex
	pending []byte
}

type playerAddr string

func (playerAddr) Network() string  { return "local" }
func (a playerAddr) String() string { return string(a) }

// NewSocketConn makes a LocalConn of a plugin's connection c, read through r.
func NewSocketConn(c net.Conn, r *bufio.Reader, p LocalPlayer) LocalConn {
	var remote net.Addr = playerAddr(p.Address)
	if a, err := net.ResolveTCPAddr("tcp", p.Address); err == nil && a.IP != nil {
		remote = a
	}
	return &socketConn{Conn: c, r: r, p: &p, remote: remote}
}

func (c *socketConn) ReadPacket() ([]byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(c.r, h[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n > maxLocalBatch {
		return nil, fmt.Errorf("batch of %d bytes: at most %d", n, maxLocalBatch)
	}
	b := make([]byte, n)
	_, err := io.ReadFull(c.r, b)
	return b, err
}

func (c *socketConn) Read(b []byte) (int, error) {
	if len(c.pending) == 0 {
		pk, err := c.ReadPacket()
		if err != nil {
			return 0, err
		}
		c.pending = pk
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *socketConn) Write(b []byte) (int, error) {
	out := binary.BigEndian.AppendUint32(make([]byte, 0, len(b)+4), uint32(len(b)))
	out = append(out, b...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.Conn.SetWriteDeadline(time.Now().Add(30 * time.Second)) // a plugin that stopped reading
	if _, err := c.Conn.Write(out); err != nil {
		_ = c.Conn.Close() // half a batch may be out: nothing after it could be read
		return 0, err
	}
	return len(b), nil
}

func (c *socketConn) RemoteAddr() net.Addr      { return c.remote }
func (c *socketConn) LocalPlayer() *LocalPlayer { return c.p }
func (c *socketConn) InProcess() bool           { return true }

// Latency is half the player's round trip, as the transports' is.
func (c *socketConn) Latency() time.Duration {
	if c.p.Ping == nil {
		return 0
	}
	return c.p.Ping() / 2
}

func (c *socketConn) BatchHeader() []byte      { return nil }
func (c *socketConn) DisableEncryption() bool  { return true }
func (c *socketConn) DisableCompression() bool { return true }
