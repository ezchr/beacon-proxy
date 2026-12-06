// Command packbot is a test client for resource pack updates through Beacon. It keeps a pack cache
// as the game does (every pack it downloaded, by uuid_version, never downloaded twice), follows
// Transfer packets (Beacon's joins again), checks that the stack names only packs it has and that a
// downloaded pack's manifest says the version it was listed under, and prints what it would show
// for a pack (its manifest description). Commands from stdin, one per line: "/server b", "quit",
// "status".
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/ezchr/beacon-proxy/internal/session"
	"github.com/sandertv/gophertunnel/minecraft/auth"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"golang.org/x/oauth2"
)

var (
	relay     = flag.String("relay", "http://127.0.0.1:19190", "Beacon direct-IP signaling address")
	tokenFile = flag.String("token", "token.json", "token.json of the Xbox account to join as")
	cacheDir  = flag.String("cache", "packbot-cache", "the bot's pack cache (the game's packcache)")
	watch     = flag.String("watch", "", "uuid of the pack whose applied content to print")
)

func tl(f string, a ...any) {
	fmt.Printf(time.Now().UTC().Format("15:04:05.000")+" "+f+"\n", a...)
}

type client struct {
	c       *proxy.ProxyConn
	listed  map[string]string // uuid -> version listed in ResourcePacksInfo
	dl      map[string]*dlState
	mu      sync.Mutex
	rid     uint64
	spawned bool
	done    chan error
}

type dlState struct {
	info *packet.ResourcePackDataInfo
	data []byte
	got  uint32
}

var sess *session.Session
var log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

func main() {
	flag.Parse()
	b, err := os.ReadFile(*tokenFile)
	if err != nil {
		fail("token: %v", err)
	}
	tok := new(oauth2.Token)
	if err := json.Unmarshal(b, tok); err != nil {
		fail("token: %v", err)
	}
	sess, err = session.SessionFromTokenSource(auth.AndroidConfig.RefreshTokenSource(tok), auth.AndroidConfig, context.Background())
	if err != nil {
		fail("session: %v", err)
	}
	_ = os.MkdirAll(*cacheDir, 0o755)
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	addr := *relay
	for {
		cl, err := join(addr)
		if err != nil {
			fail("join %s: %v", addr, err)
		}
		next := ""
	loop:
		for {
			select {
			case line, ok := <-lines:
				if !ok || line == "quit" {
					_ = cl.c.Close()
					tl("RESULT done")
					return
				}
				if line == "status" {
					cl.mu.Lock()
					tl("STATUS spawned=%v", cl.spawned)
					cl.mu.Unlock()
					continue
				}
				tl("-> %s", line)
				_ = cl.c.WritePacket(&packet.CommandRequest{CommandLine: line, CommandOrigin: protocol.CommandOrigin{Origin: protocol.CommandOriginPlayer, UUID: [16]byte{1}}, Version: "latest"})
			case e := <-cl.done:
				if t, ok := e.(transferErr); ok {
					next = t.addr
					break loop
				}
				tl("DISCONNECTED %v", e)
				fail("disconnected: %v", e)
			}
		}
		tl("TRANSFER to %s: joining again", next)
		addr = next
	}
}

type transferErr struct{ addr string }

func (t transferErr) Error() string { return "transfer to " + t.addr }

func join(addr string) (*client, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ident, err := bridge.NewClientIdentity(ctx, sess)
	if err != nil {
		return nil, err
	}
	conn, err := bridge.DialNetherNetBackend(ctx, addr, ident, log)
	if err != nil {
		return nil, err
	}
	c := proxy.NewProxyConn(conn, false)
	cd := bridge.ProbeClientData("packbot")
	cd.ServerAddress = strings.TrimPrefix(addr, "http://")
	if err := c.Login(cd, sess, protocol.CurrentProtocol); err != nil {
		return nil, err
	}
	tl("logged in to %s", addr)
	cl := &client{c: c, listed: map[string]string{}, dl: map[string]*dlState{}, done: make(chan error, 1)}
	go cl.read()
	return cl, nil
}

func (cl *client) read() {
	pool := cl.c.Pool()
	for {
		pks, err := cl.c.ReadPackets()
		if err != nil {
			cl.done <- err
			return
		}
		for _, raw := range pks {
			buf := bytes.NewBuffer(raw)
			var h packet.Header
			if h.Read(buf) != nil {
				continue
			}
			f, ok := pool[h.PacketID]
			if !ok {
				continue
			}
			pk := f()
			ok = func() (ok bool) {
				defer func() {
					if recover() != nil {
						ok = false
					}
				}()
				pk.Marshal(protocol.NewReader(bytes.NewBuffer(buf.Bytes()), 0, false))
				return true
			}()
			if !ok {
				continue
			}
			if stop := cl.handle(pk); stop != nil {
				_ = cl.c.Close()
				cl.done <- stop
				return
			}
		}
	}
}

func cached(key string) []byte {
	b, _ := os.ReadFile(filepath.Join(*cacheDir, key+".zip"))
	return b
}

// manifestOf reads a pack zip's manifest header version and description.
func manifestOf(data []byte) (version, desc string) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "?", "?"
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) != "manifest.json" {
			continue
		}
		r, _ := f.Open()
		b, _ := io.ReadAll(r)
		var m struct {
			Header struct {
				Version     any
				Description string
			}
		}
		_ = json.Unmarshal(b, &m)
		switch v := m.Header.Version.(type) {
		case []any:
			var p []string
			for _, x := range v {
				p = append(p, fmt.Sprintf("%.0f", x))
			}
			return strings.Join(p, "."), m.Header.Description
		case string:
			return v, m.Header.Description
		}
	}
	return "?", "?"
}

func (cl *client) handle(pk packet.Packet) error {
	switch pk := pk.(type) {
	case *packet.ResourcePacksInfo:
		var want []string
		var all []string
		for _, t := range pk.TexturePacks {
			key := t.UUID.String() + "_" + t.Version
			cl.listed[t.UUID.String()] = t.Version
			all = append(all, key)
			if cached(key) == nil {
				want = append(want, key)
			}
		}
		tl("PACKS listed=%v mustAccept=%v download=%v", all, pk.ResourcePackRequired, want)
		if len(want) == 0 {
			_ = cl.c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseAllPacksDownloaded})
			return nil
		}
		_ = cl.c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseSendPacks, PacksToDownload: want})
	case *packet.ResourcePackDataInfo:
		cl.dl[pk.UUID] = &dlState{info: pk, data: make([]byte, pk.Size)}
		for i := uint32(0); i < pk.ChunkCount; i++ {
			_ = cl.c.WritePacket(&packet.ResourcePackChunkRequest{UUID: pk.UUID, ChunkIndex: int32(i)})
		}
	case *packet.ResourcePackChunkData:
		d := cl.dl[pk.UUID]
		if d == nil {
			return nil
		}
		copy(d.data[pk.DataOffset:], pk.Data)
		d.got++
		if d.got < d.info.ChunkCount {
			return nil
		}
		sum := sha256.Sum256(d.data)
		if !bytes.Equal(sum[:], d.info.Hash) {
			tl("BAD hash for %s", pk.UUID)
		}
		v, desc := manifestOf(d.data)
		key := pk.UUID
		if _, ver, ok := strings.Cut(key, "_"); ok && ver != v {
			tl("BAD manifest version %s for pack listed as %s: the game would file it elsewhere", v, key)
		}
		_ = os.WriteFile(filepath.Join(*cacheDir, key+".zip"), d.data, 0o644)
		tl("DOWNLOADED %s (%d bytes, manifest %s, %q)", key, len(d.data), v, desc)
		delete(cl.dl, pk.UUID)
		if len(cl.dl) == 0 {
			_ = cl.c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseAllPacksDownloaded})
		}
	case *packet.ResourcePackStack:
		var st []string
		for _, t := range pk.TexturePacks {
			key := t.UUID + "_" + t.Version
			st = append(st, key)
			if _, listed := cl.listed[t.UUID]; listed {
				if cached(key) == nil {
					tl("BAD stack names %s, which the bot does not have (listed %s)", key, cl.listed[t.UUID])
				} else if t.UUID == *watch {
					_, desc := manifestOf(cached(key))
					tl("APPLIED %s: %q", key, desc)
				}
			}
		}
		tl("STACK disablePlayerPacks=%v %v", pk.TexturePackRequired, st)
		_ = cl.c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseCompleted})
	case *packet.StartGame:
		cl.mu.Lock()
		cl.rid = pk.EntityRuntimeID
		cl.mu.Unlock()
		_ = cl.c.WritePacket(&packet.RequestChunkRadius{ChunkRadius: 4, MaxChunkRadius: 4})
	case *packet.PlayStatus:
		if pk.Status == packet.PlayStatusPlayerSpawn {
			cl.mu.Lock()
			first := !cl.spawned
			cl.spawned = true
			rid := cl.rid
			cl.mu.Unlock()
			if first {
				tl("SPAWNED")
				_ = cl.c.WritePacket(&packet.SetLocalPlayerAsInitialised{EntityRuntimeID: rid})
			}
		}
	case *packet.ChangeDimension:
		cl.mu.Lock()
		rid := cl.rid
		cl.mu.Unlock()
		go func() {
			time.Sleep(time.Second)
			_ = cl.c.WritePacket(&packet.PlayerAction{EntityRuntimeID: rid, ActionType: protocol.PlayerActionDimensionChangeDone})
		}()
	case *packet.NetworkStackLatency:
		if pk.NeedsResponse {
			_ = cl.c.WritePacket(&packet.NetworkStackLatency{Timestamp: pk.Timestamp})
		}
	case *packet.Text:
		tl("TEXT %q", pk.Message)
	case *packet.SetTitle:
		if pk.Text != "" {
			tl("TITLE %q", pk.Text)
		}
	case *packet.Transfer:
		host := pk.Address
		if net.ParseIP(host) == nil && host != "localhost" {
			host = "127.0.0.1" // the test runs on Beacon's own machine
		}
		return transferErr{addr: fmt.Sprintf("http://%s:%d", host, pk.Port)}
	case *packet.Disconnect:
		return fmt.Errorf("kicked: %s", pk.Message)
	}
	return nil
}

func fail(f string, a ...any) {
	tl("RESULT fail: "+f, a...)
	os.Exit(1)
}
