package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// The wire: JSON-RPC 2.0, one message per line (UTF-8 JSON, '\n' after each), over a loopback TCP
// connection the plugin opens to BEACON_PLUGIN_ADDR. The first request must be hello with the
// run's BEACON_PLUGIN_SECRET; until then nothing else is answered, and a connection that has not
// said hello within helloTimeout is closed. Both sides send requests and notifications (no id);
// Beacon's ids are strings of its own ("b1", "b2"...). A connection that starts with player.open
// instead carries one player's game connection from then on (openPlayer), one that starts with
// inspect.open the packets of the players a plugin inspects (openInspect).

const (
	maxLine      = 4 << 20
	helloTimeout = 10 * time.Second
	// maxQueue is how many messages may wait for a plugin that is not reading.
	maxQueue = 8192
)

// Error codes: JSON-RPC's own, and the plugin API's (-32000 and down).
const (
	codeParse         = -32700
	codeNoMethod      = -32601
	codeInvalidParams = -32602
	codeInternal      = -32603
	codeDenied        = -32001
	codeUnsupported   = -32002
	codeFailed        = -32003
	codeUnauthorized  = -32004
	// codeRefused: Beacon refuses the player (banned, closed network, not allowed); the message
	// is what the player reads.
	codeRefused = -32005
	// codeNoPlayer: the player is not online.
	codeNoPlayer = -32006
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcConn is one plugin connection. Messages go out in the order they were sent, from a goroutine
// of their own: a plugin that stops reading never holds up a player's packets.
type rpcConn struct {
	c    net.Conn
	out  chan []byte
	once sync.Once
	gone chan struct{} // closed once the connection is ending
	// plugin is whose it is, since when; ready once the plugin says it is set up.
	plugin string
	since  time.Time
	ready  atomic.Bool
	// seq and waiting are Beacon's requests to the plugin (ask).
	seq     atomic.Uint64
	waiting sync.Map // id -> chan message
}

func newRPCConn(c net.Conn) *rpcConn {
	r := &rpcConn{c: c, out: make(chan []byte, maxQueue), gone: make(chan struct{})}
	go r.write()
	return r
}

func (r *rpcConn) write() {
	defer r.c.Close()
	for {
		select {
		case b := <-r.out:
			_ = r.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := r.c.Write(b); err != nil {
				r.close()
				return
			}
		case <-r.gone: // what was sent before the end still goes out
			_ = r.c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			for {
				select {
				case b := <-r.out:
					if _, err := r.c.Write(b); err != nil {
						return
					}
				default:
					return
				}
			}
		}
	}
}

func (r *rpcConn) send(m message) error {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	select {
	case <-r.gone:
		return errClosed
	default:
	}
	select {
	case r.out <- append(b, '\n'):
		return nil
	default:
		r.close()
		return errors.New("the plugin is not reading its messages: disconnected")
	}
}

func (r *rpcConn) notify(method string, params any) {
	b, err := json.Marshal(params)
	if err != nil {
		return
	}
	_ = r.send(message{Method: method, Params: b})
}

func (r *rpcConn) reply(id json.RawMessage, result any, err error) {
	if len(id) == 0 {
		return // a notification gets no answer
	}
	m := message{ID: id}
	if err != nil {
		var re *rpcError
		if !errors.As(err, &re) {
			re = &rpcError{Code: codeFailed, Message: err.Error()}
		}
		m.Error = re
	} else {
		if result == nil {
			result = map[string]any{}
		}
		b, merr := json.Marshal(result)
		if merr != nil {
			m.Error = &rpcError{Code: codeInternal, Message: merr.Error()}
		} else {
			m.Result = b
		}
	}
	_ = r.send(m)
}

func (r *rpcConn) close() {
	r.once.Do(func() {
		close(r.gone)
		_ = r.c.SetReadDeadline(time.Now()) // end the read loop; write closes the socket
	})
}

// readLine reads one message.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		b, err := r.ReadSlice('\n')
		if len(line)+len(b) > maxLine {
			return nil, fmt.Errorf("a message is over %d bytes", maxLine)
		}
		line = append(line, b...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}

// serveConn runs one connection: hello first, then requests until it closes.
func (p *plugin) serveConn(ctx context.Context, c net.Conn, secret string) {
	br := bufio.NewReaderSize(c, 64<<10)
	_ = c.SetReadDeadline(time.Now().Add(helloTimeout))
	first, err := readLine(br)
	if err != nil {
		_ = c.Close()
		return
	}
	var hello message
	err = json.Unmarshal(first, &hello)
	if err == nil && hello.Method == "player.open" {
		p.openPlayer(ctx, c, br, hello, secret)
		return
	}
	if err == nil && hello.Method == "versions.accept" {
		p.acceptVersion(ctx, c, br, hello, secret)
		return
	}
	if err == nil && hello.Method == "inspect.open" {
		p.openInspect(ctx, c, br, hello, secret)
		return
	}
	rc := newRPCConn(c)
	defer rc.close()
	stop := context.AfterFunc(ctx, rc.close)
	defer stop()
	if err != nil || hello.Method != "hello" {
		rc.reply(hello.ID, nil, &rpcError{Code: codeUnauthorized, Message: "say hello first"})
		return
	}
	var hp struct {
		Secret     string `json:"secret"`
		APIVersion int    `json:"api_version"`
		Version    string `json:"version"`
	}
	_ = json.Unmarshal(hello.Params, &hp)
	if !secretEqual(hp.Secret, secret) {
		p.log().Warn("plugins: a connection to the plugin port gave the wrong secret", "from", c.RemoteAddr())
		rc.reply(hello.ID, nil, &rpcError{Code: codeUnauthorized, Message: "wrong secret"})
		return
	}
	if hp.APIVersion > APIVersion {
		rc.reply(hello.ID, nil, &rpcError{Code: codeUnsupported, Message: fmt.Sprintf("plugin speaks API %d, Beacon %d", hp.APIVersion, APIVersion)})
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	rc.plugin, rc.since = p.name, time.Now()
	p.setConn(rc) // replaces an older connection of the same run
	defer func() {
		p.m.dropConn(rc)
		p.mu.Lock()
		last := p.conn == rc
		if last {
			p.conn = nil
		}
		p.mu.Unlock()
		if last {
			p.m.dropPlayers(p.name) // its players went with it
		}
	}()
	res := p.helloResult()
	if hp.APIVersion > 0 {
		// The version both speak: a plugin may refuse a Beacon that names a newer one than its own.
		res["api_version"] = min(hp.APIVersion, APIVersion)
	}
	rc.reply(hello.ID, res, nil)
	p.log().Info("plugins: connected", "plugin_version", hp.Version)

	for {
		line, err := readLine(br)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, net.ErrClosed) {
				p.log().Info("plugins: connection ended", "err", err)
			}
			return
		}
		var m message
		if err := json.Unmarshal(line, &m); err != nil {
			rc.reply(json.RawMessage(`null`), nil, &rpcError{Code: codeParse, Message: err.Error()})
			continue
		}
		if m.Method == "" {
			rc.answered(m)
			continue
		}
		run := func(m message) {
			defer func() {
				if r := recover(); r != nil {
					p.log().Error("plugins: a request panicked", "method", m.Method, "panic", r)
					rc.reply(m.ID, nil, &rpcError{Code: codeInternal, Message: "internal error"})
				}
			}()
			res, err := p.handle(rc, m.Method, m.Params)
			rc.reply(m.ID, res, err)
		}
		if inline[m.Method] {
			run(m)
		} else {
			go run(m)
		}
	}
}
