package plugins

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

// Plugin API 3, inspecting players: a connection that starts with inspect.open carries every
// inspected player's packets as binary frames (docs/PLUGINS.md, "inspect.open"). Beacon queues what
// goes to the plugin and only ever waits for the answer about a packet of the player's own.

// Frames to the plugin: a little endian uint32 length, the type, the player's number (uint32), then:
const (
	frameOpen     = 1 // JSON: bridge.InspectedPlayer
	frameBatch    = 2 // mark int64, server string, count, then each packet (varuint length first)
	frameAnswered = 3 // int64
	frameClient   = 4 // question uint32 (0: none), packet id uint32, payload
	frameServer   = 5 // name string, StartGame payload
	frameBad      = 6 // what
	frameClose    = 7
)

// Frames from the plugin.
const (
	frameVerdict = 1 // question uint32, keep byte
	frameIgnore  = 2 // player uint32
	frameAsk     = 3 // byte: whether to wait for verdicts
)

const (
	// inspectWait is how long a player's packet waits for the plugin; a plugin that is late is not
	// waited for during inspectPause.
	inspectWait  = 250 * time.Millisecond
	inspectPause = 5 * time.Second
	inspectQueue = 1 << 16
)

type idSet [1024 / 64]uint64

func (s *idSet) add(ids []uint32) {
	for _, id := range ids {
		if id < 1024 {
			s[id/64] |= 1 << (id % 64)
		}
	}
}

func (s *idSet) has(id uint32) bool { return id < 1024 && s[id/64]&(1<<(id%64)) != 0 }

// inspectConn is one plugin's inspect connection.
type inspectConn struct {
	p              *plugin
	c              net.Conn
	client, server idSet
	ask            atomic.Bool
	pausedUntil    atomic.Int64
	out            chan []byte
	gone           chan struct{}
	once           sync.Once
	seq            atomic.Uint32
	waiting        sync.Map // question -> chan bool
}

func (c *inspectConn) close() {
	c.once.Do(func() {
		close(c.gone)
		_ = c.c.Close()
	})
}

func (c *inspectConn) send(frame []byte) {
	select {
	case <-c.gone:
	case c.out <- frame:
	default:
		c.p.log().Error("plugins: the plugin does not keep up with the packets it inspects: disconnected")
		c.close()
	}
}

func (c *inspectConn) write() {
	defer c.close()
	w := bufio.NewWriterSize(c.c, 64<<10)
	for {
		select {
		case b := <-c.out:
			_ = c.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := w.Write(b); err != nil {
				return
			}
			if len(c.out) == 0 && w.Flush() != nil {
				return
			}
		case <-c.gone:
			return
		}
	}
}

func newFrame(kind byte, player uint32, size int) []byte {
	b := make([]byte, 4, 9+size)
	return binary.LittleEndian.AppendUint32(append(b, kind), player)
}

func doneFrame(b []byte) []byte {
	binary.LittleEndian.PutUint32(b, uint32(len(b)-4))
	return b
}

func appendString(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// inspection is one player's, for every plugin that inspects: bridge.Inspection.
type inspection struct {
	m   *Manager
	num uint32
	who func() bridge.InspectedPlayer
	now func() bridge.InspectedState

	mu    sync.Mutex // changes of conns, and the order of what is sent
	conns atomic.Pointer[[]inspecting]
	last  uint64 // the latest batch
	ended bool
}

type inspecting struct {
	*inspectConn
	after uint64 // the last batch before it started
}

// Inspect is bridge.Hooks.
func (m *Manager) Inspect(who func() bridge.InspectedPlayer, now func() bridge.InspectedState) bridge.Inspection {
	in := &inspection{m: m, num: m.inspectSeq.Add(1), who: who, now: now}
	in.conns.Store(&[]inspecting{})
	m.inspectMu.Lock()
	m.inspected[in] = true
	conns := make([]*inspectConn, 0, len(m.inspectors))
	for c := range m.inspectors {
		conns = append(conns, c)
	}
	m.inspectMu.Unlock()
	for _, c := range conns {
		in.add(c, false)
	}
	return in
}

// add starts the player's inspection by c.
func (in *inspection) add(c *inspectConn, resumed bool) {
	p := in.who()
	p.Resumed = resumed
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.ended || in.has(c) {
		return
	}
	p.InspectedState = in.now()
	b, err := json.Marshal(p)
	if err != nil {
		c.p.log().Error("plugins: can't describe a player to inspect", "err", err)
		return
	}
	c.send(doneFrame(append(newFrame(frameOpen, in.num, len(b)), b...)))
	conns := append([]inspecting{{c, in.last}}, *in.conns.Load()...)
	in.conns.Store(&conns)
}

func (in *inspection) has(c *inspectConn) bool {
	for _, o := range *in.conns.Load() {
		if o.inspectConn == c {
			return true
		}
	}
	return false
}

func (in *inspection) remove(c *inspectConn) {
	in.mu.Lock()
	defer in.mu.Unlock()
	conns := []inspecting{}
	for _, o := range *in.conns.Load() {
		if o.inspectConn != c {
			conns = append(conns, o)
		}
	}
	in.conns.Store(&conns)
}

func (in *inspection) Active() bool { return len(*in.conns.Load()) > 0 }

func (in *inspection) Batch(n uint64, server string, mark int64, pks [][]byte) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.last = n
	for _, c := range *in.conns.Load() {
		size, count := 0, 0
		for _, raw := range pks {
			if c.server.has(packetID(raw)) {
				size += len(raw) + 5
				count++
			}
		}
		b := newFrame(frameBatch, in.num, 8+len(server)+10+size)
		b = binary.LittleEndian.AppendUint64(b, uint64(mark))
		b = binary.AppendUvarint(appendString(b, server), uint64(count))
		for _, raw := range pks {
			if c.server.has(packetID(raw)) {
				b = append(binary.AppendUvarint(b, uint64(len(raw))), raw...)
			}
		}
		c.send(doneFrame(b))
	}
}

// packetID is the id of a raw packet for the player themselves; a split-screen guest's has none.
func packetID(raw []byte) uint32 {
	v, n := binary.Uvarint(raw)
	if n <= 0 || v>>10 != 0 {
		return 1 << 20
	}
	return uint32(v)
}

func (in *inspection) Answered(n uint64, answer int64) {
	frame := doneFrame(binary.LittleEndian.AppendUint64(newFrame(frameAnswered, in.num, 8), uint64(answer)))
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, c := range *in.conns.Load() {
		if n > c.after { // not a mark it was never told of
			c.send(frame)
		}
	}
}

func (in *inspection) Server(name string, startGame []byte) {
	b := appendString(newFrame(frameServer, in.num, len(name)+5+len(startGame)), name)
	in.each(doneFrame(append(b, startGame...)))
}

func (in *inspection) BadPacket(what string) {
	in.each(doneFrame(append(newFrame(frameBad, in.num, len(what)), what...)))
}

func (in *inspection) each(frame []byte) {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, c := range *in.conns.Load() {
		c.send(frame)
	}
}

func (in *inspection) Client(id uint32, payload []byte) bool {
	for _, c := range *in.conns.Load() {
		if !c.client.has(id) {
			continue
		}
		var q uint32
		var answer chan bool
		if c.ask.Load() && time.Now().UnixNano() >= c.pausedUntil.Load() {
			for q == 0 {
				q = c.seq.Add(1)
			}
			answer = make(chan bool, 1)
			c.waiting.Store(q, answer)
		}
		b := binary.LittleEndian.AppendUint32(newFrame(frameClient, in.num, 8+len(payload)), q)
		b = binary.LittleEndian.AppendUint32(b, id)
		b = doneFrame(append(b, payload...))
		in.mu.Lock()
		c.send(b)
		in.mu.Unlock()
		if q == 0 {
			continue
		}
		keep := true
		t := time.NewTimer(inspectWait)
		select {
		case keep = <-answer:
		case <-c.gone:
		case <-t.C:
			c.pausedUntil.Store(time.Now().Add(inspectPause).UnixNano())
			c.p.log().Warn("plugins: no answer about a player's packet, not waiting for the plugin for a while", "id", id, "for", inspectPause)
		}
		t.Stop()
		c.waiting.Delete(q)
		if !keep {
			return false
		}
	}
	return true
}

func (in *inspection) Close() {
	in.m.inspectMu.Lock()
	delete(in.m.inspected, in)
	in.m.inspectMu.Unlock()
	in.each(doneFrame(newFrame(frameClose, in.num, 0)))
	in.mu.Lock()
	in.ended = true
	in.conns.Store(&[]inspecting{})
	in.mu.Unlock()
}

// openInspect serves a connection that starts with inspect.open until the plugin's run ends.
func (p *plugin) openInspect(ctx context.Context, c net.Conn, br *bufio.Reader, m message, secret string) {
	defer c.Close()
	answer := func(e *rpcError) {
		out := message{JSONRPC: "2.0", ID: m.ID, Error: e}
		if e == nil {
			out.Result = json.RawMessage(`{}`)
		}
		b, _ := json.Marshal(out)
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, _ = c.Write(append(b, '\n'))
	}
	var a struct {
		Secret string   `json:"secret"`
		Client []uint32 `json:"client"`
		Server []uint32 `json:"server"`
		Ask    bool     `json:"ask"`
	}
	switch err := json.Unmarshal(m.Params, &a); {
	case err != nil:
		answer(&rpcError{Code: codeInvalidParams, Message: err.Error()})
		return
	case !secretEqual(a.Secret, secret):
		p.log().Warn("plugins: an inspect connection gave the wrong secret", "from", c.RemoteAddr())
		answer(&rpcError{Code: codeUnauthorized, Message: "wrong secret"})
		return
	case !p.has(PermInspect):
		answer(&rpcError{Code: codeDenied, Message: "this plugin does not have the permission " + PermInspect})
		return
	}
	ic := &inspectConn{p: p, c: c, out: make(chan []byte, inspectQueue), gone: make(chan struct{})}
	ic.client.add(a.Client)
	ic.server.add(a.Server)
	ic.ask.Store(a.Ask)
	answer(nil)
	_ = c.SetReadDeadline(time.Time{})
	stop := context.AfterFunc(ctx, ic.close)
	defer stop()
	go ic.write()
	p.m.addInspector(ic)
	defer p.m.dropInspector(ic)
	defer ic.close()

	head := make([]byte, 4)
	for {
		if _, err := io.ReadFull(br, head); err != nil {
			return
		}
		n := binary.LittleEndian.Uint32(head)
		if n == 0 || n > 64 {
			p.log().Error("plugins: bad inspect frame", "length", n)
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		switch {
		case b[0] == frameVerdict && n >= 6:
			if ch, ok := ic.waiting.LoadAndDelete(binary.LittleEndian.Uint32(b[1:])); ok {
				ch.(chan bool) <- b[5] != 0
			}
		case b[0] == frameIgnore && n >= 5:
			p.m.ignore(ic, binary.LittleEndian.Uint32(b[1:]))
		case b[0] == frameAsk && n >= 2:
			ic.ask.Store(b[1] != 0)
		}
	}
}

func (m *Manager) addInspector(c *inspectConn) {
	m.inspectMu.Lock()
	m.inspectors[c] = true
	var all []*inspection
	for in := range m.inspected {
		all = append(all, in)
	}
	m.inspectMu.Unlock()
	for _, in := range all {
		in.add(c, true)
	}
}

func (m *Manager) dropInspector(c *inspectConn) {
	m.inspectMu.Lock()
	delete(m.inspectors, c)
	var all []*inspection
	for in := range m.inspected {
		all = append(all, in)
	}
	m.inspectMu.Unlock()
	for _, in := range all {
		in.remove(c)
	}
}

func (m *Manager) ignore(c *inspectConn, num uint32) {
	m.inspectMu.Lock()
	defer m.inspectMu.Unlock()
	for in := range m.inspected {
		if in.num == num {
			in.remove(c)
			return
		}
	}
}
