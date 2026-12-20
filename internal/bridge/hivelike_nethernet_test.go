package bridge

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// hiveLikeTestPort (and the next port, for IPv6) is the shared UDP port for the end-to-end test: not 19200, so the test can run
// beside a live Beacon, and checked free before use.
const hiveLikeTestPort = 19291

// answerRecorder keeps every SDP answer the signaling server writes, to read its candidates.
type answerRecorder struct {
	next http.Handler
	mu   sync.Mutex
	sdps []string
}

type teeWriter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (t *teeWriter) Write(b []byte) (int, error) { t.buf.Write(b); return t.ResponseWriter.Write(b) }

func (a *answerRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tw := &teeWriter{ResponseWriter: w}
	a.next.ServeHTTP(tw, r)
	if r.Method == http.MethodPost {
		a.mu.Lock()
		a.sdps = append(a.sdps, tw.buf.String())
		a.mu.Unlock()
	}
}

// candidates returns the a=candidate lines of an answer.
func candidates(sdp string) []string {
	var out []string
	for _, line := range strings.Split(sdp, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "a=candidate:") {
			out = append(out, line)
		}
	}
	return out
}

// TestHiveLikeNetherNet runs Beacon's NetherNet player path end to end on loopback: the direct-ip
// HTTP signaling and a nethernet listener built from netherNetSettings, a ProxyConn login as
// relay.go runs it, and real clients dialing in over WebRTC. It checks the three things the
// 26.70 Hive capture showed: no encryption handshake before LoginSuccess, every connection on one
// UDP port, and IPv4 candidates only.
func TestHiveLikeNetherNet(t *testing.T) {
	testHiveLike(t, Config{NetherNetUDPPort: hiveLikeTestPort})
}

// TestHiveLikeNetherNetIPv6 turns nethernet-ipv6 on: IPv6 candidates come back, still on the one
// port.
func TestHiveLikeNetherNetIPv6(t *testing.T) {
	testHiveLike(t, Config{NetherNetUDPPort: hiveLikeTestPort + 1, NetherNetIPv6: true})
}

var localPort = regexp.MustCompile(`:(\d+) \(resolved`)

func testHiveLike(t *testing.T, cfg Config) {
	hiveLikeTestPort := cfg.NetherNetUDPPort
	if pc, err := net.ListenPacket("udp4", ":"+strconv.Itoa(hiveLikeTestPort)); err != nil {
		t.Skipf("udp port %d in use: %v", hiveLikeTestPort, err)
	} else {
		pc.Close()
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var settings webrtc.SettingEngine
	err := netherNetSettingsWith(&settings, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	signaling := newHTTPSignalingServer(log, nil)
	ln, err := nethernet.ListenConfig{
		IssueServerIdentity: func(context.Context) (*nethernet.Identity, error) {
			return nethernet.ServerIdentity(serverKey, "self")
		},
		Log:                  log,
		API:                  webrtc.NewAPI(webrtc.WithSettingEngine(settings)),
		DisableTrickleICE:    true,
		VerifyClientIdentity: verifyClientIdentity,
	}.Listen(signaling)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	rec := &answerRecorder{next: signaling}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	type result struct {
		local     string
		encrypted bool
		xuid      string
		err       error
	}
	results := make(chan result, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nc *nethernet.Conn) {
				relay := proxy.NewProxyConn(nc, true)
				relay.SetAuthEnabled(false) // offline logins: Xbox verification is not under test
				relay.SetClientEncryption(true)
				relay.SetSkipEncryptionOnSecureTransport(true)
				err := relay.ReadLoop()
				if err == nil {
					err = relay.WritePacket(&packet.PlayStatus{Status: packet.PlayStatusLoginSuccess})
				}
				results <- result{local: nc.LocalAddr().String(), encrypted: relay.EncryptionEnabled(), xuid: relay.IdentityData().XUID, err: err}
			}(c.(*nethernet.Conn))
		}
	}()

	const players = 3
	var wg sync.WaitGroup
	firstPackets := make(chan string, players)
	for i := 0; i < players; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			firstPackets <- joinPlain(t, srv.URL, "253544079290490"+strconv.Itoa(i), log)
		}(i)
	}
	wg.Wait()
	close(firstPackets)
	for first := range firstPackets {
		if first != "PlayStatus LoginSuccess" {
			t.Errorf("client's first packet after Login: %s, want PlayStatus LoginSuccess", first)
		}
	}

	ports := map[string]bool{}
	for i := 0; i < players; i++ {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("relay login: %v", r.err)
			}
			if r.encrypted {
				t.Errorf("player %s: encryption handshake ran", r.xuid)
			}
			port := "?"
			if m := localPort.FindStringSubmatch(r.local); m != nil {
				port = m[1]
			}
			ports[port] = true
			t.Logf("player %s joined, server side %s, encrypted %v", r.xuid, r.local, r.encrypted)
		case <-time.After(20 * time.Second):
			t.Fatal("relay never finished a login")
		}
	}
	if len(ports) != 1 || !ports[strconv.Itoa(hiveLikeTestPort)] {
		t.Errorf("server-side UDP ports %v, want only %d", ports, hiveLikeTestPort)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.sdps) != players {
		t.Fatalf("%d answers recorded, want %d", len(rec.sdps), players)
	}
	sawIPv6 := false
	for _, sdp := range rec.sdps {
		cands := candidates(sdp)
		if len(cands) == 0 {
			t.Errorf("answer has no candidates:\n%s", sdp)
		}
		for _, c := range cands {
			t.Log(c)
			f := strings.Fields(c)
			if len(f) < 6 {
				t.Errorf("malformed candidate: %s", c)
				continue
			}
			if strings.Contains(f[4], ":") {
				sawIPv6 = true
				if !cfg.NetherNetIPv6 {
					t.Errorf("IPv6 candidate offered with nethernet-ipv6 off: %s", c)
				}
			}
			if f[5] != strconv.Itoa(hiveLikeTestPort) {
				t.Errorf("candidate not on the shared port: %s", c)
			}
		}
	}
	if cfg.NetherNetIPv6 && !sawIPv6 {
		t.Error("nethernet-ipv6 on, but no IPv6 candidate offered")
	}
}

// joinPlain dials in as a 26.70-shaped client: RequestNetworkSettings, Login signed by the key
// its NetherNet identity proved, then it reports the first packet the server sends back.
func joinPlain(t *testing.T, url, xuid string, log *slog.Logger) string {
	key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	// The token only has to carry the cpk: verifyClientToken checks its times and key, and the
	// login (offline here) is what is matched against that key.
	id, err := nethernet.ServerIdentity(key, "self")
	if err != nil {
		t.Error(err)
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := DialNetherNetBackend(ctx, url, id, log)
	if err != nil {
		t.Errorf("dial: %v", err)
		return ""
	}
	defer conn.Close()
	enc, dec := packet.NewEncoder(conn), packet.NewDecoder(conn)
	write := func(pk packet.Packet) error {
		b := bytes.NewBuffer(nil)
		(&packet.Header{PacketID: pk.ID()}).Write(b)
		pk.Marshal(protocol.NewWriter(b, 0))
		return enc.Encode([][]byte{b.Bytes()})
	}
	read := func() (packet.Packet, error) {
		pks, err := dec.Decode()
		if err != nil {
			return nil, err
		}
		buf := bytes.NewBuffer(pks[0])
		h := &packet.Header{}
		if err := h.Read(buf); err != nil {
			return nil, err
		}
		pool := packet.NewServerPool()
		f, ok := pool[h.PacketID]
		if !ok {
			return &packet.Unknown{PacketID: h.PacketID}, nil
		}
		pk := f()
		pk.Marshal(protocol.NewReader(buf, 0, false))
		return pk, nil
	}

	if err := write(&packet.RequestNetworkSettings{ClientProtocol: protocol.CurrentProtocol}); err != nil {
		t.Error(err)
		return ""
	}
	pk, err := read()
	if err != nil {
		t.Errorf("read NetworkSettings: %v", err)
		return ""
	}
	ns, ok := pk.(*packet.NetworkSettings)
	if !ok {
		t.Errorf("want NetworkSettings, got %T", pk)
		return ""
	}
	compression, _ := packet.CompressionByID(ns.CompressionAlgorithm)
	enc.EnableCompression(compression, int(ns.CompressionThreshold))
	dec.EnableCompression(compression, 16*1024*1024)

	identity := login.IdentityData{XUID: xuid, Identity: uuid.NewString(), DisplayName: "Tester" + xuid[len(xuid)-1:]}
	client := login.ClientData{
		DeviceOS: 7, GameVersion: "1.26.70", LanguageCode: "en_GB", ServerAddress: url,
		SkinID: "skin", SkinResourcePatch: base64.StdEncoding.EncodeToString([]byte("{}")), ThirdPartyName: identity.DisplayName,
	}
	if err := write(&packet.Login{ClientProtocol: protocol.CurrentProtocol, ConnectionRequest: login.EncodeOffline(identity, client, key, false)}); err != nil {
		t.Error(err)
		return ""
	}
	pk, err = read()
	if err != nil {
		t.Errorf("read after Login: %v", err)
		return ""
	}
	switch pk := pk.(type) {
	case *packet.PlayStatus:
		if pk.Status == packet.PlayStatusLoginSuccess {
			return "PlayStatus LoginSuccess"
		}
		return "PlayStatus " + strconv.Itoa(int(pk.Status))
	case *packet.ServerToClientHandshake:
		return "ServerToClientHandshake"
	default:
		return fmt.Sprintf("%T", pk)
	}
}
