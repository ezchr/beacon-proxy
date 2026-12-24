package bridge

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Packet logging, to find out what really goes between players and servers: the debug command of
// the console and of the control API (the console command debug). It writes to a file of its own in
// debug/, stops by itself, and costs nothing while off. A player's login is logged as what it
// said, not as the packet, which holds their Xbox tokens.

const (
	debugFor      = 5 * time.Minute
	debugMaxBytes = 50 << 20
	debugKeep     = 10
	debugDir      = "debug"
	// debugMaxText is how much of a packet's contents a line shows.
	debugMaxText = 2000
)

// debugNoisy are the packets that go by many times a second, which quiet leaves out.
var debugNoisy = map[string]bool{
	"PlayerAuthInput": true, "MovePlayer": true, "MoveActorAbsolute": true, "MoveActorDelta": true,
	"SetActorMotion": true, "SetActorData": true, "LevelChunk": true, "SubChunk": true, "SubChunkRequest": true,
	"NetworkChunkPublisherUpdate": true, "UpdateBlock": true, "LevelSoundEvent": true, "LevelEvent": true,
	"Animate": true, "UpdateAttributes": true, "ClientCacheBlobStatus": true, "ClientCacheMissResponse": true,
	"NetworkStackLatency": true, "SetTime": true, "TickSync": true, "SpawnParticleEffect": true,
}

// debugPackets are the packets by ID, to name and read them.
var debugPackets = sync.OnceValue(func() map[uint32]func() packet.Packet {
	out := map[uint32]func() packet.Packet{}
	for id, f := range packet.NewServerPool() {
		out[id] = f
	}
	for id, f := range packet.NewClientPool() {
		out[id] = f
	}
	return out
})

// debugName is a packet's name, such as Text.
func debugName(id uint32) string {
	if f, ok := debugPackets()[id]; ok {
		return strings.TrimPrefix(fmt.Sprintf("%T", f()), "*packet.")
	}
	return "Unknown" + strconv.Itoa(int(id))
}

// debugTypes finds the packet names typed, in any case. It returns the first it doesn't know.
func debugTypes(typed []string) (map[string]bool, string) {
	known := map[string]string{}
	for id := range debugPackets() {
		n := debugName(id)
		known[strings.ToLower(n)] = n
	}
	out := map[string]bool{}
	for _, t := range typed {
		n, ok := known[strings.ToLower(t)]
		if !ok {
			return nil, t
		}
		out[n] = true
	}
	return out, ""
}

// debugFilter says which packets a run logs.
type debugFilter struct {
	player string          // lower case; "" for everyone
	types  map[string]bool // only these
	skip   map[string]bool // not these
	quiet  bool            // not the ones in debugNoisy
	from   string          // "client" or "server": only what they send
	server string          // only on this server
	has    string          // lower case: only packets with this in them
	// sent also logs what Beacon writes to each side after its changes (to-client, to-server).
	sent bool
	// json writes JSON lines (.jsonl) with every packet's contents instead of text; raw adds each
	// payload as hex (not for debugSecret packets).
	json, raw bool
	// nolimit drops the time and size limits, for runs without a console (BEACON_DEBUG).
	nolimit bool
}

// debugParse reads the words after the player. It returns what it can't read.
func debugParse(words []string, f *debugFilter) string {
	var types, skip []string
	for _, w := range words {
		l := strings.ToLower(w)
		switch {
		case l == "quiet":
			f.quiet = true
		case l == "sent":
			f.sent = true
		case l == "json":
			f.json = true
		case l == "raw":
			f.json, f.raw = true, true
		case l == "nolimit":
			f.nolimit = true
		case l == "client" || l == "server":
			f.from = l
		case strings.HasPrefix(l, "on:") && len(l) > 3:
			f.server = w[3:]
		case strings.HasPrefix(l, "has:") && len(l) > 4:
			f.has = l[4:]
		case strings.HasPrefix(w, "-") && len(w) > 1:
			skip = append(skip, w[1:])
		default:
			types = append(types, w)
		}
	}
	var bad string
	if f.types, bad = debugTypes(types); bad != "" {
		return bad
	}
	f.skip, bad = debugTypes(skip)
	return bad
}

// debugRun is packet logging under way.
type debugRun struct {
	debugFilter
	path     string
	started  time.Time
	mu       sync.Mutex
	file     *os.File
	w        *bufio.Writer
	written  int64
	lines    int64
	seen     sync.Map // players with their line written
	stopOnce sync.Once
	timer    *time.Timer
}

var debugActive atomic.Pointer[debugRun]

// debugPacket logs a packet if packet logging takes it. dir is who sent it.
// hdr is the packet's whole header varuint: the line shows it and its sub-client bits 10-11 and 12-13.
func (s *switchSession) debugPacket(dir string, hdr uint32, id uint32, payload []byte) {
	d := debugActive.Load()
	if d == nil || (d.player != "" && d.player != strings.ToLower(s.id.DisplayName)) {
		return
	}
	name := debugName(id)
	switch {
	case len(d.types) > 0 && !d.types[name],
		d.skip[name],
		d.quiet && len(d.types) == 0 && debugNoisy[name],
		d.from != "" && d.from != dir,
		!d.sent && strings.HasPrefix(dir, "to-"):
		return
	}
	server := s.serverName()
	if d.server != "" && !strings.EqualFold(d.server, server) {
		return
	}
	if d.json {
		s.debugJSON(d, dir, hdr, id, name, server, payload)
		return
	}
	// Contents for one player or chosen packets: everything from everyone would be too much.
	contents := ""
	if d.player != "" || len(d.types) > 0 || d.has != "" {
		contents = debugContents(id, payload)
	}
	if d.has != "" && !strings.Contains(strings.ToLower(contents), d.has) {
		return
	}
	if _, seen := d.seen.LoadOrStore(s.id.XUID+s.id.DisplayName, true); !seen {
		for _, l := range strings.Split(strings.Join([]string{s.debugWho(), s.debugLogin(), s.debugSkin(d)}, "\n"), "\n") {
			if d.json {
				b, _ := json.Marshal(map[string]string{"note": l})
				l = string(b)
			}
			d.write(l, false)
		}
	}
	line := fmt.Sprintf("%s  %-16s %-8s %-6s hdr=%#05x b10=%d b12=%d %-28s %6d B", time.Now().Format("15:04:05.000"), s.id.DisplayName, server, dir, hdr, (hdr>>10)&3, (hdr>>12)&3, name, len(payload))
	if contents != "" {
		line += "  " + contents
	}
	d.write(line, true)
}

// debugDevice names a device OS number.
func debugDevice(os int) string {
	names := []string{"unknown", "Android", "iOS", "macOS", "FireOS", "GearVR", "HoloLens", "Windows UWP", "Windows", "Dedicated", "tvOS", "PlayStation", "Switch", "Xbox", "Windows Phone", "Linux"}
	if os > 0 && os < len(names) {
		return names[os]
	}
	return "device " + strconv.Itoa(os)
}

// debugWho is the line that says who a player is, the first time they show up in a log.
func (s *switchSession) debugWho() string {
	ip := "unknown"
	if s.conn != nil {
		if a := s.remoteIP(); a != "" {
			ip = a
		}
	}
	return fmt.Sprintf("# player %s xuid=%s ip=%s device=%s model=%q version=%s", s.id.DisplayName, s.id.XUID, ip, debugDevice(int(s.cd.DeviceOS)), s.cd.DeviceModel, s.cd.GameVersion)
}

// debugLogin is what the player's login said, read from it: the login packet itself holds their
// Xbox tokens, which stay out of logs. Long values, the skin's images and models, are only measured.
func (s *switchSession) debugLogin() string {
	data, err := json.Marshal(s.cd)
	if err != nil {
		return "# login: " + err.Error()
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return "# login: " + err.Error()
	}
	for k, v := range fields {
		switch t := v.(type) {
		case string:
			if len(t) > 200 {
				fields[k] = fmt.Sprintf("(%d characters)", len(t))
			}
		case []any:
			fields[k] = fmt.Sprintf("(%d entries)", len(t))
		}
	}
	id, _ := json.Marshal(s.id)
	out, _ := json.Marshal(fields)
	lines := []string{"# identity " + string(id), "# login " + string(out)}
	// The multiplayer token was checked when Beacon let the player in (online, by Minecraft's keys).
	mp := "accepted at login"
	if s.host != nil {
		lines = append(lines, debugLoginTokens("SubClientLogin", s.loginRequest, mp)...)
	} else if s.client == nil {
	} else if req := debugConnectionRequest(s.client.RawLoginPacket()); req != nil {
		lines = append(lines, debugLoginTokens("Login", req, mp)...)
	}
	return strings.Join(lines, "\n")
}

// debugMojangKey is the key Minecraft's services sign Xbox login chains with.
const debugMojangKey = "MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAECRXueJeTDqNRRgJi/vlRufByu/2G0i2Ebt6YMar5QX/R0DIIyrJMcUpruK4QveTfJSTp3Shlq4Gk34cD/4GUWwkv0DVuzeuB+tXija7HBxii03NHDbPAD0AKnLr2wdAp"

// debugConnectionRequest is the connection request of a whole Login packet as read (header first).
func debugConnectionRequest(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	buf := bytes.NewBuffer(raw)
	h := &packet.Header{}
	if h.Read(buf) != nil || h.PacketID != packet.IDLogin {
		return nil
	}
	pk := &packet.Login{}
	if decodeInto(pk, buf.Bytes()) != nil {
		return nil
	}
	return pk.ConnectionRequest
}

// debugLoginTokens describes every token of a login request, one line each: which it is, the
// whole token, its decoded header and claims (in the order they were sent), issuer, key, times,
// signature and its fingerprint (the first 12 hex digits of the signature's SHA-256: the same
// fingerprint in two logins is the same token sent twice), and what checking the signature
// found: xbox-signed (by Minecraft's key), self-signed (by the key in its own header), invalid,
// or for the multiplayer token mpResult (it is checked online at login).
func debugLoginTokens(kind string, request []byte, mpResult string) []string {
	buf := bytes.NewBuffer(request)
	var n int32
	if binary.Read(buf, binary.LittleEndian, &n) != nil || n <= 0 || int(n) > buf.Len() {
		return []string{"# " + kind + " token: the request could not be read"}
	}
	var r struct {
		AuthenticationType *int     `json:"AuthenticationType"`
		Certificate        string   `json:"Certificate"`
		Chain              []string `json:"chain"`
		Token              string   `json:"Token"`
	}
	if err := json.Unmarshal(buf.Next(int(n)), &r); err != nil {
		return []string{"# " + kind + " token: " + err.Error()}
	}
	if r.Certificate != "" {
		var c struct {
			Chain []string `json:"chain"`
		}
		if err := json.Unmarshal([]byte(r.Certificate), &c); err == nil {
			r.Chain = c.Chain
		}
	}
	var clientData string
	if binary.Read(buf, binary.LittleEndian, &n) == nil && n > 0 && int(n) <= buf.Len() {
		clientData = string(buf.Next(int(n)))
	}
	auth := -1
	if r.AuthenticationType != nil {
		auth = *r.AuthenticationType
	}
	out := []string{fmt.Sprintf("# %s tokens: authentication type %d, chain length %d, multiplayer token %v, client data %v",
		kind, auth, len(r.Chain), r.Token != "", clientData != "")}
	prevKey := "" // the identityPublicKey the chain hands on
	for i, t := range r.Chain {
		d := debugToken(t)
		switch {
		case d.err != "":
		case i > 0 && d.x5u != prevKey:
			d.result = "invalid: not signed by the key the token before it handed on"
		case d.x5u == debugMojangKey && d.valid:
			d.result = "xbox-signed"
		}
		if k, ok := d.claims["identityPublicKey"].(string); ok {
			prevKey = k
		}
		out = append(out, d.line(kind, fmt.Sprintf("chain[%d]", i)))
	}
	if r.Token != "" {
		d := debugToken(r.Token)
		if d.err == "" {
			d.result = mpResult + " (" + d.alg + ": checked online, not here)"
		}
		out = append(out, d.line(kind, "multiplayer token"))
	}
	if clientData != "" {
		d := debugToken(clientData)
		cpk := prevKey
		if r.Token != "" {
			if t := debugToken(r.Token); t.claims != nil {
				if k, ok := t.claims["cpk"].(string); ok {
					cpk = k
				}
			}
		}
		if d.err == "" && cpk != "" && d.x5u != cpk {
			d.result = "invalid: not signed by the player's key"
		}
		// The client data is the skin and device: its long values are only measured (as in the login
		// line above), and the token itself is left out, it is mostly the skin.
		if d.claims != nil {
			short := map[string]any{}
			for k, v := range d.claims {
				switch t := v.(type) {
				case string:
					if len(t) > 200 {
						v = fmt.Sprintf("(%d characters)", len(t))
					}
				case []any:
					v = fmt.Sprintf("(%d entries)", len(t))
				}
				short[k] = v
			}
			d.payload, _ = json.Marshal(short)
		}
		d.token = "(left out: " + strconv.Itoa(len(d.token)) + " characters)"
		out = append(out, d.line(kind, "client data"))
	}
	return out
}

// debugTok is one decoded token.
type debugTok struct {
	token, sig, alg, x5u, result, err string
	header, payload                   json.RawMessage
	claims                            map[string]any
	valid                             bool
}

// debugToken decodes a JWT and checks an ES384 signature with the key in its own header.
func debugToken(t string) debugTok {
	d := debugTok{token: t}
	parts := strings.Split(t, ".")
	if len(parts) != 3 {
		d.err, d.result = "not a JWT", "invalid"
		return d
	}
	h, err1 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[0], "="))
	p, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	sig, err3 := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err1 != nil || err2 != nil || err3 != nil || !json.Valid(h) || !json.Valid(p) {
		d.err, d.result = "could not decode it", "invalid"
		return d
	}
	var hc, pc bytes.Buffer // one line: the game ends its client data JSON with a line break
	_ = json.Compact(&hc, h)
	_ = json.Compact(&pc, p)
	d.header, d.payload, d.sig = hc.Bytes(), pc.Bytes(), parts[2]
	var hdr struct {
		Alg string `json:"alg"`
		X5U string `json:"x5u"`
	}
	_ = json.Unmarshal(h, &hdr)
	_ = json.Unmarshal(p, &d.claims)
	d.alg, d.x5u = hdr.Alg, hdr.X5U
	d.result = "not checked (" + hdr.Alg + ")"
	if hdr.Alg == "ES384" && hdr.X5U != "" {
		d.result = "invalid: bad signature"
		der, err := base64.StdEncoding.DecodeString(hdr.X5U)
		if err == nil {
			if k, err := x509.ParsePKIXPublicKey(der); err == nil {
				if ek, ok := k.(*ecdsa.PublicKey); ok && len(sig) == 96 {
					sum := sha512.Sum384([]byte(parts[0] + "." + parts[1]))
					if ecdsa.Verify(ek, sum[:], new(big.Int).SetBytes(sig[:48]), new(big.Int).SetBytes(sig[48:])) {
						d.valid, d.result = true, "self-signed"
					}
				}
			}
		}
	}
	return d
}

// line is the token's log line.
func (d debugTok) line(kind, which string) string {
	if d.err != "" {
		return fmt.Sprintf("# %s %s: invalid: %s (%d characters) token=%s", kind, which, d.err, len(d.token), d.token)
	}
	fp := sha256.Sum256([]byte(d.sig))
	times := ""
	for _, k := range []string{"nbf", "iat", "exp"} {
		if v, ok := d.claims[k].(float64); ok {
			times += fmt.Sprintf(" %s=%s", k, time.Unix(int64(v), 0).UTC().Format(time.RFC3339))
		}
	}
	iss, _ := d.claims["iss"].(string)
	key := d.x5u
	if k, ok := d.claims["identityPublicKey"].(string); ok {
		key = k
	} else if k, ok := d.claims["cpk"].(string); ok {
		key = k
	}
	return fmt.Sprintf("# %s %s: %s fingerprint=%s iss=%q key=%s%s header=%s claims=%s signature=%s token=%s",
		kind, which, d.result, hex.EncodeToString(fp[:6]), iss, key, times, d.header, d.payload, d.sig, d.token)
}

// debugRefusedLogin logs a login Beacon turned away, with its tokens, while packet logging runs.
func debugRefusedLogin(raw []byte, remote string, err error) {
	d := debugActive.Load()
	if d == nil {
		return
	}
	lines := []string{fmt.Sprintf("# refused login from %s: %v", remote, err)}
	if req := debugConnectionRequest(raw); req != nil {
		lines = append(lines, debugLoginTokens("Login", req, "refused")...)
	}
	for _, l := range lines {
		if d.json {
			b, _ := json.Marshal(map[string]string{"note": l})
			l = string(b)
		}
		d.write(l, false)
	}
}

// debugSkin saves the player's skin as a picture beside the log and says where.
func (s *switchSession) debugSkin(d *debugRun) string {
	w, h := s.cd.SkinImageWidth, s.cd.SkinImageHeight
	pix, err := base64.StdEncoding.DecodeString(s.cd.SkinData)
	if err != nil || w <= 0 || h <= 0 || len(pix) != w*h*4 {
		return fmt.Sprintf("# skin %q: no picture (%dx%d, %d bytes)", s.cd.SkinID, w, h, len(pix))
	}
	name := strings.Map(func(r rune) rune {
		if r == ' ' || r == '/' || r == '\\' || r == '.' {
			return '_'
		}
		return r
	}, s.id.DisplayName)
	path := strings.TrimSuffix(d.path, ".log") + "-" + name + ".png"
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "# skin: " + err.Error()
	}
	defer f.Close()
	img := &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
	if err := png.Encode(f, img); err != nil {
		return "# skin: " + err.Error()
	}
	return fmt.Sprintf("# skin %q %dx%d persona=%v saved as %s", s.cd.SkinID, w, h, s.cd.PersonaSkin, path)
}

// debugSecret are the packets whose contents are never logged: login tokens, the handshake that
// sets up encryption, and purchase receipts. A log is kept and passed around, so nothing in it may
// be of use to anyone who gets hold of it.
var debugSecret = map[string]bool{
	"Login": true, "SubClientLogin": true, "ServerToClientHandshake": true, "ClientToServerHandshake": true,
	"PurchaseReceipt": true,
}

// debugSecretCommands take a password, as login plugins do.
var debugSecretCommands = map[string]bool{
	"login": true, "l": true, "log": true, "register": true, "reg": true, "changepassword": true,
	"changepass": true, "cp": true, "password": true, "pass": true, "passwd": true, "auth": true,
}

// debugRedact takes what is secret out of a packet that is otherwise fine to log.
func debugRedact(pk packet.Packet) {
	switch p := pk.(type) {
	case *packet.ResourcePacksInfo:
		for i := range p.TexturePacks {
			if p.TexturePacks[i].ContentKey != "" {
				p.TexturePacks[i].ContentKey = "(hidden)" // what decrypts the pack
			}
		}
	case *packet.CommandRequest:
		p.CommandLine = debugCommandLine(p.CommandLine)
	case *packet.ModalFormResponse:
		if data, ok := p.ResponseData.Value(); ok {
			p.ResponseData = protocol.Option(debugFormResponse(data))
		}
	}
}

// debugCommandLine hides what follows a command that takes a password.
func debugCommandLine(line string) string {
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "/"))
	if len(f) > 1 && debugSecretCommands[strings.ToLower(f[0])] {
		return "/" + f[0] + " (hidden)"
	}
	return line
}

// debugFormResponse hides what a player typed into a form, which can be anything, and keeps which
// buttons and options they chose.
func debugFormResponse(data []byte) []byte {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return []byte(`"(hidden)"`)
	}
	var hide func(v any) any
	hide = func(v any) any {
		switch t := v.(type) {
		case string:
			return "(typed text)"
		case []any:
			for i := range t {
				t[i] = hide(t[i])
			}
		}
		return v
	}
	out, _ := json.Marshal(hide(v))
	return out
}

// debugContents is a packet's fields as text.
func debugContents(id uint32, payload []byte) string {
	f, ok := debugPackets()[id]
	if !ok {
		return "(unknown packet)"
	}
	pk := f()
	if debugSecret[debugName(id)] {
		return "(hidden: it holds secrets)"
	}
	if err := decodeInto(pk, payload); err != nil {
		return "(could not read it)"
	}
	debugRedact(pk)
	text := strings.ReplaceAll(fmt.Sprintf("%+v", pk), "\n", " ")
	if len(text) > debugMaxText {
		text = strings.ToValidUTF8(text[:debugMaxText], "") + " ...cut"
	}
	return text
}

// write adds a line; count says whether it is a packet.
func (d *debugRun) write(line string, count bool) {
	d.mu.Lock()
	if d.w == nil {
		d.mu.Unlock()
		return
	}
	n, _ := d.w.WriteString(line + "\n")
	d.written += int64(n)
	if count {
		d.lines++
	}
	if d.nolimit {
		_ = d.w.Flush() // a run without a console may end by being killed: keep every line
	}
	over := d.written >= debugMaxBytes && !d.nolimit
	d.mu.Unlock()
	if over {
		go d.stop("it reached the size limit")
	}
}

// stop ends the run, once.
func (d *debugRun) stop(why string) {
	d.stopOnce.Do(func() {
		debugActive.CompareAndSwap(d, nil)
		d.timer.Stop()
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.json {
			_, _ = fmt.Fprintf(d.w, "{\"stopped\":%q,\"packets\":%d}\n", why, d.lines)
		} else {
			_, _ = fmt.Fprintf(d.w, "# stopped: %s, %d packets\n", why, d.lines)
		}
		_ = d.w.Flush()
		_ = d.file.Close()
		d.w = nil
	})
}

// debugStart begins a run.
func debugStart(filter debugFilter) (*debugRun, error) {
	if err := os.MkdirAll(debugDir, 0o755); err != nil {
		return nil, err
	}
	debugPrune()
	now := time.Now()
	ext := ".log"
	if filter.json {
		ext = ".jsonl"
	}
	path := filepath.Join(debugDir, "packets-"+now.Format("2006-01-02_15-04-05")+ext)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	d := &debugRun{debugFilter: filter, path: path, started: now, file: f, w: bufio.NewWriter(f)}
	if !filter.json {
		_, _ = fmt.Fprintf(d.w, "# time  player  server  from  packet  size  contents\n")
	}
	limit := debugFor
	if filter.nolimit {
		limit = 100 * 365 * 24 * time.Hour
	}
	d.timer = time.AfterFunc(limit, func() { d.stop("the time limit passed") })
	if old := debugActive.Swap(d); old != nil {
		old.stop("a new one started")
	}
	return d, nil
}

// debugPrune leaves room for one more file among the newest debugKeep.
func debugPrune() {
	files, _ := filepath.Glob(filepath.Join(debugDir, "packets-*.log"))
	jsonl, _ := filepath.Glob(filepath.Join(debugDir, "packets-*.jsonl"))
	files = append(files, jsonl...)
	slices.Sort(files) // names sort by time
	for len(files) >= debugKeep {
		_ = os.Remove(files[0])
		skins, _ := filepath.Glob(strings.TrimSuffix(strings.TrimSuffix(files[0], ".log"), ".jsonl") + "-*.png")
		for _, skin := range skins {
			_ = os.Remove(skin)
		}
		files = files[1:]
	}
}

// debugHelp is what debug says with nothing to do.
func debugHelp() []string {
	return []string{
		"debug <player>            log what one player sends and gets, with contents",
		"debug <player> Text       only those packets (any number of names)",
		"debug all                 every packet of everyone: names and sizes",
		"debug all Text            everyone, those packets, with contents",
		"Filters, in any mix after the player:",
		"  Text MobEquipment       only these packets",
		"  -MovePlayer             not this packet",
		"  quiet                   not movement, chunks and what else goes by all the time",
		"  client / server         only what that side sends",
		"  on:survival             only on this server",
		"  has:diamond             only packets with this word in them",
		"  sent                    also what Beacon sends each side after its changes (to-client, to-server)",
		"  json                    JSON lines with every packet's contents (.jsonl)",
		"  raw                     json, plus each payload as hex (shows what players type: keep it private)",
		"  nolimit                 no time or size limit",
		"debug off                 stop and show the file",
		"It stops by itself after 5 minutes or 50 MB. Files are in " + debugDir + "/, the newest 10 are kept.",
	}
}

// DebugCommand runs the debug command, for the console and the control API. A name with spaces goes
// in quotes.
func DebugCommand(line string) []string {
	args := splitCommand(line)
	if len(args) == 0 {
		out := []string{"Packet logging is off."}
		if d := debugActive.Load(); d != nil {
			d.mu.Lock()
			lines := d.lines
			d.mu.Unlock()
			out = []string{fmt.Sprintf("Logging to %s: %d packets so far, %s left.", d.path, lines, (debugFor - time.Since(d.started)).Round(time.Second))}
		}
		return append(out, debugHelp()...)
	}
	if strings.EqualFold(args[0], "off") {
		d := debugActive.Load()
		if d == nil {
			return []string{"Packet logging is off."}
		}
		d.stop("debug off")
		return []string{fmt.Sprintf("Stopped. %d packets are in %s.", d.lines, d.path)}
	}
	player := args[0]
	if strings.EqualFold(player, "all") {
		player = ""
	}
	filter := debugFilter{player: strings.ToLower(player)}
	if bad := debugParse(args[1:], &filter); bad != "" {
		return []string{fmt.Sprintf("There is no packet called %s. Names are as in Text, MobEquipment or InventoryTransaction.", bad)}
	}
	d, err := debugStart(filter)
	if err != nil {
		return []string{"Could not start: " + err.Error()}
	}
	who := "everyone"
	if player != "" {
		who = player
	}
	limit := "for 5 minutes"
	if filter.nolimit {
		limit = "with no time limit"
	}
	return []string{fmt.Sprintf("Logging %s to %s %s. Stop with: debug off", who, d.path, limit)}
}

// debugJSON writes one packet as a JSON line (the json filter): time, player, server, dir (client or
// server: read by Beacon from that side; to-client or to-server: written by Beacon to it), the
// header and its sub-client bits, id, name, payload size, the decoded fields and, with raw, the
// payload as hex. Secret packets keep only their size.
func (s *switchSession) debugJSON(d *debugRun, dir string, hdr, id uint32, name, server string, payload []byte) {
	line := struct {
		T      float64         `json:"t"`
		Player string          `json:"player"`
		Server string          `json:"server"`
		Dir    string          `json:"dir"`
		Hdr    uint32          `json:"hdr"`
		Sub    [2]uint32       `json:"sub"`
		ID     uint32          `json:"id"`
		Name   string          `json:"name"`
		Len    int             `json:"len"`
		Hex    string          `json:"hex,omitempty"`
		Fields json.RawMessage `json:"fields,omitempty"`
		Error  string          `json:"error,omitempty"`
	}{T: float64(time.Now().UnixMicro()) / 1e6, Player: s.id.DisplayName, Server: server, Dir: dir, Hdr: hdr,
		Sub: [2]uint32{(hdr >> 10) & 3, (hdr >> 12) & 3}, ID: id, Name: name, Len: len(payload)}
	if !debugSecret[name] {
		if d.raw {
			line.Hex = hex.EncodeToString(payload)
		}
		if f, ok := debugPackets()[id]; ok {
			pk := f()
			if err := decodeInto(pk, payload); err != nil {
				line.Error = "could not read it: " + err.Error()
			} else {
				debugRedact(pk)
				if b, err := json.Marshal(pk); err != nil {
					line.Error = err.Error()
				} else {
					line.Fields = b
				}
			}
		}
	}
	if d.has != "" && !strings.Contains(strings.ToLower(string(line.Fields)), d.has) {
		return
	}
	if b, err := json.Marshal(line); err == nil {
		d.write(string(b), true)
	}
}

// DebugAtStart starts packet logging as Beacon starts when the environment variable BEACON_DEBUG
// holds the debug command's words (e.g. "all json raw sent nolimit"), for runs without a console.
func DebugAtStart() []string {
	if v := strings.TrimSpace(os.Getenv("BEACON_DEBUG")); v != "" {
		return DebugCommand(v)
	}
	return nil
}
