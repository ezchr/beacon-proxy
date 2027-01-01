package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
	"github.com/ezchr/beacon-proxy/internal/plugins"
	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/text"
)

// The console's test command, only with -offline: players without a game and empty servers, for
// trying plugins. What a test player's game would show is printed.

const testUsage = `Usage: test servers                 start two empty servers, test1 and test2
       test join <name> [server]    a player joins
       test <name> <text>           they chat, or run a /command
       test <name> pick <n>         they press button n of the open menu (from 0)
       test <name> close            they close it
       test leave <name>            they leave`

type testPlayer struct {
	c    *minecraft.Conn
	mu   sync.Mutex
	form *packet.ModalFormRequest
	kind string
}

var (
	testMu      sync.Mutex
	testPlayers = map[string]*testPlayer{}
)

func testCommand(f []string) []string {
	if !offlineMode {
		return []string{"test only works with beacon -offline."}
	}
	switch {
	case len(f) == 1 && f[0] == "servers":
		return testServers()
	case (len(f) == 2 || len(f) == 3) && f[0] == "join":
		server := ""
		if len(f) == 3 {
			server = f[2]
		}
		if err := testJoin(f[1], server); err != nil {
			return []string{fmt.Sprintf("%s could not join: %v", f[1], err)}
		}
		return []string{fmt.Sprintf("%s joined, with XUID %s (put it under admins in beacon.toml to try admin commands).", f[1], testXUID(f[1]))}
	case len(f) < 2:
		return strings.Split(testUsage, "\n")
	}
	name, rest := f[0], f[1:]
	if f[0] == "leave" {
		name, rest = f[1], nil
	}
	testMu.Lock()
	p := testPlayers[strings.ToLower(name)]
	testMu.Unlock()
	if p == nil {
		return []string{fmt.Sprintf("No test player %q is on: test join %s", name, name)}
	}
	var err error
	switch line := strings.Join(rest, " "); {
	case rest == nil:
		err = p.c.Close()
	case strings.HasPrefix(line, "/"):
		err = p.c.WritePacket(&packet.CommandRequest{CommandLine: line, CommandOrigin: protocol.CommandOrigin{Origin: protocol.CommandOriginPlayer}})
	case line == "close" || rest[0] == "pick" && len(rest) == 2:
		err = p.answer(rest)
	default:
		err = p.c.WritePacket(&packet.Text{TextType: packet.TextTypeChat, SourceName: name, Message: line, XUID: testXUID(name)})
	}
	if err != nil {
		return []string{err.Error()}
	}
	return nil
}

// testXUID is a made-up XUID, always the same for a name.
func testXUID(name string) string {
	h := sha256.Sum256([]byte("beacon-test-player:" + strings.ToLower(name)))
	return fmt.Sprintf("2999%012d", binary.BigEndian.Uint64(h[:8])%1_000_000_000_000)
}

func (p *testPlayer) answer(f []string) error {
	p.mu.Lock()
	form, kind := p.form, p.kind
	p.form = nil
	p.mu.Unlock()
	if form == nil {
		return fmt.Errorf("no menu is open")
	}
	r := &packet.ModalFormResponse{FormID: form.FormID}
	if f[0] == "close" {
		r.CancelReason = protocol.Option[uint8](packet.ModalFormCancelReasonUserClosed)
		return p.c.WritePacket(r)
	}
	n, err := strconv.Atoi(f[1])
	if err != nil {
		return fmt.Errorf("pick: use the button's number")
	}
	answer := strconv.Itoa(n)
	if kind == "modal" { // its first button is true
		answer = strconv.FormatBool(n == 0)
	}
	r.ResponseData = protocol.Option([]byte(answer))
	return p.c.WritePacket(r)
}

// testNetwork dials the relay in this process.
type testNetwork struct{ name, server string }

func (n testNetwork) DialContext(context.Context, string) (net.Conn, error) {
	p := bridge.LocalPlayer{Name: n.name, Address: "127.0.0.1:1", Server: n.server, Edition: "bedrock", Plugin: "test"}
	a, b := net.Pipe()
	go serveLocal(processCtx, bridge.NewSocketConn(b, bufio.NewReader(b), p), slog.Default())
	return bridge.NewSocketConn(a, bufio.NewReader(a), p), nil
}
func (testNetwork) PingContext(context.Context, string) ([]byte, error) { return nil, net.ErrClosed }
func (testNetwork) Listen(string) (minecraft.NetworkListener, error)    { return nil, net.ErrClosed }

func testJoin(name, server string) error {
	key := strings.ToLower(name)
	testMu.Lock()
	on := testPlayers[key] != nil
	testMu.Unlock()
	if on {
		return fmt.Errorf("they are on already")
	}
	network := "beacon-test-" + key
	minecraft.RegisterNetwork(network, func(*slog.Logger) minecraft.Network { return testNetwork{name, server} })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d := minecraft.Dialer{ClientLogin: true, KeepXBLIdentityData: true, ErrorLog: slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityData: login.IdentityData{DisplayName: name, XUID: testXUID(name), Identity: uuid.NewSHA1(uuid.Nil, []byte(key)).String()},
		ClientData: login.ClientData{ArmSize: "wide", SkinColour: "#0", DeviceModel: "Beacon test player", DeviceOS: protocol.DeviceWin10, SkinImageWidth: 64, SkinImageHeight: 64,
			SkinData: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{90, 60, 30, 255}, 64*64))}}
	c, err := d.DialContext(ctx, network, "127.0.0.1:19132")
	if err != nil {
		return err
	}
	if err := c.DoSpawnContext(ctx); err != nil {
		_ = c.Close()
		return err
	}
	p := &testPlayer{c: c}
	testMu.Lock()
	testPlayers[key] = p
	testMu.Unlock()
	go p.read(name)
	return nil
}

// read prints what the player's game would show.
func (p *testPlayer) read(name string) {
	show := func(what, line string) {
		if line = text.Clean(line); line != "" {
			fmt.Printf("[%s] %s%s\n", name, what, line)
		}
	}
	defer func() {
		testMu.Lock()
		delete(testPlayers, strings.ToLower(name))
		testMu.Unlock()
	}()
	for {
		pk, err := p.c.ReadPacket()
		if err != nil {
			show("left: ", err.Error())
			return
		}
		switch pk := pk.(type) {
		case *packet.Text:
			show("", pk.Message)
		case *packet.SetTitle:
			what := map[int32]string{packet.TitleActionSetTitle: "title: ", packet.TitleActionSetSubtitle: "subtitle: ", packet.TitleActionSetActionBar: "action bar: "}[pk.ActionType]
			if what != "" {
				show(what, pk.Text)
			}
		case *packet.ToastRequest:
			show("toast: ", pk.Title+": "+pk.Message)
		case *packet.Transfer:
			show("sent to ", net.JoinHostPort(pk.Address, strconv.Itoa(int(pk.Port))))
		case *packet.ChangeDimension:
			_ = p.c.WritePacket(&packet.PlayerAction{EntityRuntimeID: p.c.GameData().EntityRuntimeID, ActionType: protocol.PlayerActionDimensionChangeDone})
		case *packet.NetworkStackLatency:
			_ = p.c.WritePacket(&packet.NetworkStackLatency{Timestamp: pk.Timestamp * 1_000_000}) // as the game does
		case *packet.ModalFormRequest:
			var form struct {
				Type, Title, Button1, Button2 string
				Buttons                       []struct{ Text string }
			}
			_ = json.Unmarshal(pk.FormData, &form)
			p.mu.Lock()
			p.form, p.kind = pk, form.Type
			p.mu.Unlock()
			show("menu: ", form.Title)
			var buttons []string
			for _, b := range form.Buttons {
				buttons = append(buttons, b.Text)
			}
			if form.Type == "modal" {
				buttons = []string{form.Button1, form.Button2}
			}
			for i, b := range buttons {
				show(fmt.Sprintf("  %d ", i), strings.ReplaceAll(b, "\n", ", "))
			}
		}
	}
}

// testServers starts test1 and test2: empty worlds that repeat what they hear.
func testServers() (out []string) {
	for _, name := range []string{"test1", "test2"} {
		runningMu.Lock()
		have := slices.ContainsFunc(running.Servers, func(s bridge.ServerConfig) bool { return strings.EqualFold(s.Name, name) })
		runningMu.Unlock()
		if have {
			out = append(out, name+" is there already.")
			continue
		}
		l, err := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: slog.New(slog.NewTextHandler(io.Discard, nil))}.Listen("raknet", "127.0.0.1:0")
		if err != nil {
			return append(out, err.Error())
		}
		go func() {
			<-processCtx.Done()
			_ = l.Close()
		}()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go serveTestWorld(c.(*minecraft.Conn), name)
			}
		}()
		h := pluginHost{log: slog.Default()}
		if err := h.AddServer("test", plugins.ServerDef{Name: name, Address: l.Addr().String(), Transport: "raknet"}); err != nil {
			return append(out, err.Error())
		}
		out = append(out, name+" is up.")
	}
	// Beacon reads a new server's content first; players can't join before.
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if n := pluginNetwork(); n.Learned("test1") && n.Learned("test2") {
			break
		}
	}
	return out
}

func serveTestWorld(c *minecraft.Conn, name string) {
	defer c.Close()
	if err := c.StartGame(minecraft.GameData{WorldName: name, EntityRuntimeID: 1, EntityUniqueID: 1, ChunkRadius: 4,
		PlayerPosition: [3]float32{0, 70, 0}, BaseGameVersion: protocol.CurrentVersion}); err != nil {
		return
	}
	for x := int32(-2); x < 2; x++ {
		for z := int32(-2); z < 2; z++ { // a move ends once the ground at the spawn is there
			col := bridge.EmptyColumn([2]int32{x, z}, packet.DimensionOverworld)
			col.SubChunkCount, col.RawPayload = 1, append([]byte{8, 1, 1, 0}, col.RawPayload...) // the lowest 16 blocks: one kind
			_ = c.WritePacket(col)
		}
	}
	say := func(m string) { _ = c.WritePacket(&packet.Text{TextType: packet.TextTypeRaw, Message: m}) }
	for {
		pk, err := c.ReadPacket()
		if err != nil {
			return
		}
		switch pk := pk.(type) {
		case *packet.Text:
			say(name + " heard: " + pk.Message)
		case *packet.CommandRequest:
			say(name + " got the command " + pk.CommandLine)
		case *packet.ScriptMessage:
			say(name + " got a message on " + pk.Identifier + ": " + string(pk.Data))
		}
	}
}
