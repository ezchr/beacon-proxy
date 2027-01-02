package plugins

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

// A plugin that takes players of other game versions (versions.take) gets the connection of each
// one as it arrives: Beacon tells it (player.incoming), and it opens a connection for it
// (versions.accept) that carries the game's batches both ways, each after its length, as they are.

const (
	// acceptTimeout is how long the plugin gets to open the connection.
	acceptTimeout = 10 * time.Second
	// maxBatch is the largest batch the plugin may send.
	maxBatch = 16 << 20
)

type acceptedConn struct {
	c  net.Conn
	br *bufio.Reader
}

// OtherVersions is where a player of another version goes: nil while no plugin takes them.
func (m *Manager) OtherVersions() bridge.OtherVersionTaker {
	m.mu.Lock()
	var taker *plugin
	var names []string
	for name := range m.plugins {
		names = append(names, name)
	}
	slices.Sort(names)
	var rc *rpcConn
	for _, name := range names {
		p := m.plugins[name]
		p.mu.Lock()
		if p.takes != nil && p.takes == p.conn {
			taker, rc = p, p.conn
		}
		p.mu.Unlock()
		if taker != nil {
			break
		}
	}
	m.mu.Unlock()
	if taker == nil {
		return nil
	}
	return func(ctx context.Context, v bridge.OtherVersion) bool {
		id := "v" + strconv.FormatUint(m.versionSeq.Add(1), 10)
		ch := make(chan acceptedConn, 1)
		taker.incoming.Store(id, ch)
		taker.origins.Store(id, v.Origin)
		defer taker.origins.Delete(id)
		rc.notify("player.incoming", fields{"connection": id, "protocol": v.Protocol, "address": v.Address, "key": v.Key, "raknet": v.RakNet})
		wait := time.NewTimer(acceptTimeout)
		defer wait.Stop()
		var a acceptedConn
		select {
		case a = <-ch:
		case <-wait.C:
		case <-ctx.Done():
		}
		if a.c == nil {
			if _, waiting := taker.incoming.LoadAndDelete(id); waiting {
				taker.log().Warn("plugins: the plugin did not take a player of another version", "protocol", v.Protocol)
				return false
			}
			a = <-ch // taken just now
		}
		carry(v.Conn, a)
		return true
	}
}

// acceptVersion is versions.accept, the first line of a connection for a player handed over.
func (p *plugin) acceptVersion(ctx context.Context, c net.Conn, br *bufio.Reader, m message, secret string) {
	var a struct {
		Secret     string `json:"secret"`
		Connection string `json:"connection"`
	}
	_ = json.Unmarshal(m.Params, &a)
	answer := func(e *rpcError) {
		out := message{JSONRPC: "2.0", ID: m.ID, Error: e}
		if e == nil {
			out.Result = json.RawMessage(`{}`)
		}
		b, _ := json.Marshal(out)
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, _ = c.Write(append(b, '\n'))
		_ = c.SetWriteDeadline(time.Time{})
	}
	if !secretEqual(a.Secret, secret) {
		p.log().Warn("plugins: a player connection gave the wrong secret", "from", c.RemoteAddr())
		answer(&rpcError{Code: codeUnauthorized, Message: "wrong secret"})
		_ = c.Close()
		return
	}
	ch, ok := p.incoming.LoadAndDelete(a.Connection)
	if !ok {
		answer(&rpcError{Code: codeNoPlayer, Message: "no such connection (it may have waited too long)"})
		_ = c.Close()
		return
	}
	answer(nil)
	_ = c.SetReadDeadline(time.Time{})
	context.AfterFunc(ctx, func() { _ = c.Close() }) // the plugin's run ended
	ch.(chan acceptedConn) <- acceptedConn{c, br}
}

// carry moves batches between the player's game and the plugin until either side ends.
func carry(game bridge.LocalBatches, a acceptedConn) {
	defer func() {
		_ = a.c.Close()
		time.Sleep(time.Second) // the plugin's last words (a kick's reason) get to the game first
		_ = game.Close()
	}()
	go func() {
		defer a.c.Close()
		for {
			b, err := game.ReadPacket()
			if err != nil {
				return
			}
			framed := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(b)), uint32(len(b)))
			if _, err := a.c.Write(append(framed, b...)); err != nil {
				return
			}
		}
	}()
	var h [4]byte
	for {
		if _, err := io.ReadFull(a.br, h[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(h[:])
		if n > maxBatch {
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(a.br, b); err != nil {
			return
		}
		if _, err := game.Write(b); err != nil {
			return
		}
	}
}
