package bridge

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Plugins see and act on every player of the network through here (docs/plugins.md): what happens to
// a player is told or asked with Hooks, and what a plugin does to one is a method of Network below.

// PlayerInfo is a player as plugins see them.
type PlayerInfo struct {
	XUID string `json:"xuid"`
	Name string `json:"name"`
	UUID string `json:"uuid,omitempty"`
	// Server is "" until they are on one.
	Server string `json:"server"`
	// Address is where they connected from: ip or ip:port.
	Address string `json:"address,omitempty"`
	// Edition is "bedrock", or what the plugin that brought them in says ("java").
	Edition string `json:"edition"`
	// Role is "admin", "moderator" or "" (beacon.toml).
	Role string `json:"role,omitempty"`
	// World is the Friends-tab world or door they came in by, "direct IP" for the address door.
	World string `json:"world,omitempty"`
	// JoinAddress is the address they typed.
	JoinAddress string `json:"join_address,omitempty"`
	Protocol    int32  `json:"protocol,omitempty"`
	Version     string `json:"version,omitempty"`
	Language    string `json:"language,omitempty"`
	DeviceOS    int    `json:"device_os,omitempty"`
	DeviceModel string `json:"device_model,omitempty"`
	// Ping is in ms, -1 when not known.
	Ping int `json:"ping"`
	// Plugin is the plugin that brought them in.
	Plugin string `json:"plugin,omitempty"`
	// SplitScreen marks a split-screen player on another player's console.
	SplitScreen bool      `json:"split_screen,omitempty"`
	Since       time.Time `json:"since,omitzero"`
}

// Hooks is what the relay tells and asks plugins; the plugin manager implements it. The questions
// wait for the plugins, on the goroutine that reads the player's packets where they are about one.
type Hooks interface {
	// CheckLogin is asked about every verified login before Beacon's own checks. LoginRefused tells
	// that one it let through was refused by something else.
	CheckLogin(d LoginDetails) (message string, refused bool)
	LoginRefused(p PlayerInfo, why string)
	// Inspect starts a player's inspection. who describes them and now gives their state, for a
	// plugin that starts later too.
	Inspect(who func() InspectedPlayer, now func() InspectedState) Inspection
	// Login: may the player join? The message is what a refused one reads.
	Login(p PlayerInfo) (message string, refused bool)
	// ChooseServer is the server the player joins first, "" for order's.
	ChooseServer(p PlayerInfo, order []string) string
	// BeforeSwitch is asked before a move to server: go, go elsewhere (to), or stay. reason is why
	// their server let them go, "" for a move they or someone else asked for.
	BeforeSwitch(p PlayerInfo, server, reason string) (to, message string, refused bool)
	// Kicked is asked when the player's server let them go: a server to go to first ("" for next's),
	// or a message to disconnect them with.
	Kicked(p PlayerInfo, server, reason string, next []string) (to, disconnect string)
	// Chat returns the message to send on; false: none.
	Chat(p PlayerInfo, message string) (string, bool)
	// Command returns the command line to go on with; false: none.
	Command(p PlayerInfo, line string) (string, bool)
	// RunCommand runs a plugin's own command; false: no plugin has it. It does not wait.
	RunCommand(p PlayerInfo, line string, say func(string)) bool
	// OwnsCommand reports whether a plugin has a command of that name or alias, whoever may use it:
	// Beacon's own command of that name is out of the way while it does.
	OwnsCommand(name string) bool
	// Commands are the plugins' commands for a player.
	Commands(p PlayerInfo) []CommandSpec
	// WantsPacket reports whether any plugin asked for the packet; Packet gives it to them and
	// returns the payload to go on with, false for none.
	WantsPacket(toClient bool, id uint32) bool
	Packet(xuid string, toClient bool, id uint32, payload []byte) ([]byte, bool)
	// ServerMessage is a message from the player's server (pluginmessage.go).
	ServerMessage(p PlayerInfo, channel string, data []byte)
	// ServerList may change the entry players see in their server list.
	ServerList(e ListEntry) ListEntry

	Joined(p PlayerInfo)
	Left(p PlayerInfo)
	Switched(p PlayerInfo, from string)
}

// ListEntry is what a server list shows of Beacon.
type ListEntry struct {
	Name       string `json:"name"`
	Level      string `json:"level"`
	Players    int    `json:"players"`
	MaxPlayers int    `json:"max_players"`
}

// CommandSpec is a plugin's command.
type CommandSpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	// Overloads are the forms it takes, each a list of parameters; none: no parameters.
	Overloads [][]CommandParam `json:"overloads,omitempty"`
	// Role is who may use it: "" for everyone, "moderator" (and admins) or "admin".
	Role string `json:"role,omitempty"`
	// Permission is a permission node its players need.
	Permission string `json:"permission,omitempty"`
}

// CommandParam is a parameter of a CommandSpec.
type CommandParam struct {
	Name string `json:"name"`
	// Type is string, text (the rest of the line), int, float, bool, player, server or enum.
	Type     string   `json:"type"`
	Options  []string `json:"options,omitempty"` // for enum
	Optional bool     `json:"optional,omitempty"`
}

type hooksBox struct{ h Hooks }

var hooksPtr atomic.Pointer[hooksBox]

// SetHooks sets the plugins' hooks (nil: none).
func SetHooks(h Hooks) {
	if h == nil {
		hooksPtr.Store(nil)
		return
	}
	hooksPtr.Store(&hooksBox{h})
}

func pluginHooks() Hooks {
	if b := hooksPtr.Load(); b != nil {
		return b.h
	}
	return nil
}

func (n *Network) roleOf(xuid, name string) string {
	switch {
	case n == nil:
		return ""
	case n.IsAdmin(xuid, name):
		return "admin"
	case isModerator(xuid, name):
		return "moderator"
	}
	return ""
}

// Role is a player's role by XUID, online or not.
func (n *Network) Role(xuid string) string { return n.roleOf(xuid, "") }

func pingMS(xuid string) int {
	if d, ok := playerPing(xuid); ok {
		return int(d.Milliseconds())
	}
	return -1
}

// newInfo fills in what a login says about a player.
func newInfo(n *Network, cfg Config, id login.IdentityData, cd login.ClientData, proto int32, conn net.Conn, java *LocalPlayer) PlayerInfo {
	p := PlayerInfo{XUID: id.XUID, Name: id.DisplayName, UUID: id.Identity, Edition: "bedrock", World: cfg.World,
		JoinAddress: cd.ServerAddress, Protocol: proto, Version: cd.GameVersion, Language: cd.LanguageCode,
		DeviceOS: int(cd.DeviceOS), DeviceModel: cd.DeviceModel, Ping: pingMS(id.XUID), Role: n.roleOf(id.XUID, id.DisplayName)}
	if conn != nil && conn.RemoteAddr() != nil {
		p.Address = conn.RemoteAddr().String()
		if _, _, ip, _ := dcVerdict(conn.RemoteAddr()); ip != nil {
			p.Address = ip.String()
		}
	}
	if java != nil {
		p.Edition, p.Plugin = "java", java.Plugin
		if java.Edition != "" {
			p.Edition = java.Edition
		}
		if java.Address != "" {
			p.Address = java.Address
		}
	}
	return p
}

func loginInfo(n *Network, cfg Config, client *proxy.ProxyConn, id login.IdentityData, conn net.Conn, java *LocalPlayer) PlayerInfo {
	return newInfo(n, cfg, id, client.ClientData(), client.Protocol(), conn, java)
}

// playerInfo is the session's player as plugins see them now.
func (s *switchSession) playerInfo() PlayerInfo {
	if s.pp != nil {
		p, ok := pluginPlayer(s.pp.XUID)
		if !ok {
			p = *s.pp
		}
		return s.n.infoOfPlugin(p)
	}
	p := newInfo(s.n, s.cfg, s.id, s.cd, s.proto, s.conn, s.java)
	p.Server, p.SplitScreen = s.serverName(), s.host != nil
	s.mu.Lock()
	p.Since = s.joined
	s.mu.Unlock()
	return p
}

func (n *Network) infoOfPlugin(p PluginPlayer) PlayerInfo {
	return PlayerInfo{XUID: p.XUID, Name: p.Name, UUID: p.UUID, Server: p.Server, Address: p.Address, Edition: "java",
		World: pluginPlayerWorld, Ping: pingMS(p.XUID), Plugin: p.Plugin, Since: p.Since, Role: n.roleOf(p.XUID, p.Name)}
}

func (s *switchSession) announceJoin() {
	s.mu.Lock()
	s.joined, s.announced = time.Now(), true
	s.mu.Unlock()
	if h := pluginHooks(); h != nil {
		h.Joined(s.playerInfo())
	}
}

func (s *switchSession) announceLeave() {
	s.mu.Lock()
	told := s.announced
	s.announced = false
	s.mu.Unlock()
	pluginForms.Range(func(k, v any) bool {
		if k.(formKey).s == s {
			if v, ok := pluginForms.LoadAndDelete(k); ok {
				close(v.(chan []byte))
			}
		}
		return true
	})
	if h := pluginHooks(); told && h != nil {
		h.Left(s.playerInfo())
	}
}

// pluginFirstServer lets the plugins pick the server a joining player goes to first.
func (s *switchSession) pluginFirstServer(order []ServerConfig) []ServerConfig {
	h := pluginHooks()
	if h == nil {
		return order
	}
	name := h.ChooseServer(s.playerInfo(), serverNames(order))
	if name == "" {
		return order
	}
	to := s.n.server(name)
	if to == nil || !to.Allows(s.id.XUID) || !to.Accepts(s.proto) || s.java != nil && to.JavaNative {
		s.log.Warn("network: a plugin chose a first server the player can't join, using the usual order", "server", name)
		return order
	}
	return append([]ServerConfig{*to}, withoutServer(order, to.Name)...)
}

func withoutServer(order []ServerConfig, name string) []ServerConfig {
	return slices.DeleteFunc(slices.Clone(order), func(c ServerConfig) bool { return strings.EqualFold(c.Name, name) })
}

// clientSubOf is the sub-client whose packets the session handles itself.
func clientSubOf(s *switchSession) byte {
	if s.host != nil {
		return s.sub
	}
	return 0
}

// pluginPacket gives a packet to the plugins and returns what goes on, nil for nothing. Plugins see
// packets as the client does: its entity, block and item numbers.
func (s *switchSession) pluginPacket(h Hooks, toClient bool, raw []byte) []byte {
	id, payload, err := splitPacket(raw)
	if err != nil {
		return raw
	}
	out, ok := h.Packet(s.id.XUID, toClient, id, payload)
	if !ok {
		return nil
	}
	if out == nil {
		return raw
	}
	head := raw[:len(raw)-len(payload)]
	return append(append(make([]byte, 0, len(head)+len(out)), head...), out...)
}

// say sends the player a line as it is (§ codes, no colour tags).
func (s *switchSession) say(line string) {
	if s.reply != nil {
		s.reply(line)
		return
	}
	s.sendClient(&packet.Text{TextType: packet.TextTypeRaw, Message: line})
}

// addPluginCommands puts the plugins' commands in a command list, over Beacon's and the server's of
// the same name.
func (s *switchSession) addPluginCommands(pk *packet.AvailableCommands, enum func(string, []string) uint32) bool {
	h := pluginHooks()
	if h == nil {
		return false
	}
	added := false
	for _, c := range h.Commands(s.playerInfo()) {
		cmd := protocol.Command{Name: c.Name, Description: c.Description, AliasesOffset: math.MaxUint32}
		if len(c.Aliases) > 0 {
			cmd.AliasesOffset = enum(c.Name+"Aliases", append([]string{c.Name}, c.Aliases...))
		}
		for _, o := range c.Overloads {
			var params []protocol.CommandParameter
			for _, p := range o {
				t := uint32(protocol.CommandArgTypeString)
				switch p.Type {
				case "text":
					t = protocol.CommandArgTypeRawText
				case "int":
					t = protocol.CommandArgTypeInt
				case "float":
					t = protocol.CommandArgTypeFloat
				case "player":
					t = protocol.CommandArgTypeTarget
				case "bool":
					t = protocol.CommandArgEnum | enum("Boolean", []string{"true", "false"})
				case "server":
					t = nameList(pk, "server", s.n.serverNamesFor(s.id.XUID))
				case "enum":
					if plainWords(p.Options) {
						t = protocol.CommandArgEnum | enum(enumTitle(p.Name), p.Options)
					} else if len(p.Options) > 0 {
						t = nameList(pk, enumTitle(p.Name), p.Options)
					}
				}
				params = append(params, protocol.CommandParameter{Name: p.Name, Type: protocol.CommandArgValid | t, Optional: p.Optional})
			}
			cmd.Overloads = append(cmd.Overloads, protocol.CommandOverload{Parameters: params})
		}
		if len(cmd.Overloads) == 0 {
			cmd.Overloads = []protocol.CommandOverload{{}}
		}
		if i := slices.IndexFunc(pk.Commands, func(o protocol.Command) bool { return strings.EqualFold(o.Name, c.Name) }); i >= 0 {
			pk.Commands[i] = cmd
		} else {
			pk.Commands = append(pk.Commands, cmd)
		}
		added = true
	}
	return added
}

// enumTitle is the name a plugin's list of options shows in the hint: its parameter's.
func enumTitle(param string) string {
	if param == "" {
		return "Option"
	}
	return strings.ToUpper(param[:1]) + param[1:]
}

// plainWords reports whether options can be an ordinary enum, which the client can't show with
// capitals (nameList).
func plainWords(options []string) bool {
	return len(options) > 0 && !slices.ContainsFunc(options, func(o string) bool {
		return o != strings.ToLower(o) || strings.Contains(o, " ")
	})
}

// pluginOwns reports whether a plugin has the command a line starts with.
func pluginOwns(line string) bool {
	h := pluginHooks()
	if h == nil {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "/"), " ")
	return h.OwnsCommand(name)
}

// RefreshCommands sends every player their command list again, after the plugins' commands changed.
func (n *Network) RefreshCommands() {
	n.sessions.Range(func(_, v any) bool {
		s := v.(*switchSession)
		s.mu.Lock()
		raw, l := s.commandList, s.cur
		s.mu.Unlock()
		if raw == nil || l == nil || l.rw == nil {
			return true
		}
		_, payload, err := splitPacket(raw)
		if err != nil {
			return true
		}
		if out, err := l.rw.rewrite(s.injectCommands(raw, payload), true, s.pool); err == nil {
			_ = s.writeClient(out)
		}
		return true
	})
}

// ErrNotHere is returned for a player who is not online.
var ErrNotHere = errors.New("that player is not online")

// ErrNeedsRelay is returned for what only works on a player whose connection Beacon relays: one a
// plugin only reported (players.join) has none here.
var ErrNeedsRelay = errors.New("that player's connection does not pass through Beacon (their plugin only reports them)")

func (n *Network) session(xuid string) (*switchSession, bool) {
	if v, ok := n.sessions.Load(xuid); ok {
		return v.(*switchSession), true
	}
	return nil, false
}

// relayed is the session of a player whose connection is relayed.
func (n *Network) relayed(xuid string) (*switchSession, error) {
	if s, ok := n.session(xuid); ok {
		return s, nil
	}
	if _, ok := pluginPlayer(xuid); ok {
		return nil, ErrNeedsRelay
	}
	return nil, ErrNotHere
}

// PlayerInfos are all the players on the network.
func (n *Network) PlayerInfos() []PlayerInfo {
	out := []PlayerInfo{}
	n.sessions.Range(func(_, v any) bool {
		s := v.(*switchSession)
		s.mu.Lock()
		in := s.announced
		s.mu.Unlock()
		if in { // not one still on the resource pack screen
			out = append(out, s.playerInfo())
		}
		return true
	})
	for _, p := range pluginPlayerList() {
		out = append(out, n.infoOfPlugin(p))
	}
	slices.SortFunc(out, func(a, b PlayerInfo) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out
}

// Say sends a player lines of chat (§ codes).
func (n *Network) Say(xuid string, lines ...string) error {
	if s, ok := n.session(xuid); ok {
		for _, l := range lines {
			s.say(l)
		}
		return nil
	}
	if _, ok := pluginPlayer(xuid); ok && PluginPlayerActions != nil {
		return PluginPlayerActions.Message(xuid, lines...)
	}
	return ErrNotHere
}

// Title is what ShowTitle shows; the times are in ticks (20 a second), all 0 for the usual ones.
type Title struct {
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle"`
	ActionBar string `json:"action_bar"`
	FadeIn    int32  `json:"fade_in"`
	Stay      int32  `json:"stay"`
	FadeOut   int32  `json:"fade_out"`
}

// ShowTitle shows a title, a subtitle or a line above the hotbar.
func (n *Network) ShowTitle(xuid string, t Title) error {
	s, err := n.relayed(xuid)
	if err != nil {
		return err
	}
	var pks []packet.Packet
	add := func(action int32, text string) {
		pks = append(pks, &packet.SetTitle{ActionType: action, Text: text, FadeInDuration: t.FadeIn, RemainDuration: t.Stay, FadeOutDuration: t.FadeOut})
	}
	if t.FadeIn == 0 && t.Stay == 0 && t.FadeOut == 0 {
		t.FadeIn, t.Stay, t.FadeOut = 10, 70, 20
	}
	if t.Title != "" || t.Subtitle != "" {
		add(packet.TitleActionSetDurations, "")
		if t.Subtitle != "" {
			add(packet.TitleActionSetSubtitle, t.Subtitle)
		}
		title := t.Title
		if title == "" {
			title = " " // a subtitle only shows with a title
		}
		add(packet.TitleActionSetTitle, title)
	}
	if t.ActionBar != "" {
		add(packet.TitleActionSetActionBar, t.ActionBar)
	}
	s.sendClient(pks...)
	return nil
}

// Toast shows a small box at the top of the player's screen.
func (n *Network) Toast(xuid, title, message string) error {
	s, err := n.relayed(xuid)
	if err != nil {
		return err
	}
	s.sendClient(&packet.ToastRequest{Title: title, Message: message})
	return nil
}

// KickPlayer disconnects a player with reason.
func (n *Network) KickPlayer(xuid, reason string) error {
	if s, ok := n.session(xuid); ok {
		s.disconnect(reason)
		return nil
	}
	if _, ok := pluginPlayer(xuid); ok && pluginKick(xuid, reason) {
		return nil
	}
	return ErrNotHere
}

// Connect moves a player to server and waits for the outcome: nil once the server has taken them.
func (n *Network) Connect(xuid, server string) error {
	to := n.server(server)
	if to == nil {
		return fmt.Errorf("no server called %q", server)
	}
	s, ok := n.session(xuid)
	if !ok {
		if _, ok := pluginPlayer(xuid); ok {
			return n.movePlugin(xuid, *to)
		}
		return ErrNotHere
	}
	if handled, err := s.javaMove(*to); handled {
		return err
	}
	if err := s.checkSwitch(*to, ""); err != nil {
		return err
	}
	s.switchTo(*to, "")
	switch now := s.serverName(); {
	case s.rejoining.Load():
		return nil // joining again for the server's resource packs, and landing there
	case s.ctx.Err() != nil:
		return errors.New("the player left")
	case !strings.EqualFold(now, to.Name):
		return fmt.Errorf("the player is still on %s", now)
	}
	return nil
}

// TransferPlayer sends a player to another address (host:port), off this network.
func (n *Network) TransferPlayer(xuid, address string) error {
	s, err := n.relayed(xuid)
	if err != nil {
		return err
	}
	if s.java != nil && s.java.JavaTransfer != nil {
		return s.java.JavaTransfer(address) // their game follows no Bedrock transfer
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host, port = address, "19132"
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" {
		return fmt.Errorf("address %q: give host:port", address)
	}
	s.sendClient(&packet.Transfer{Address: host, Port: uint16(p)})
	return nil
}

// SendPacket sends a packet to a player's client, or to their server as if the client had sent it.
// Its numbers are the client's, as in Hooks.Packet.
func (n *Network) SendPacket(xuid string, toClient bool, id uint32, payload []byte) error {
	s, err := n.relayed(xuid)
	if err != nil {
		return err
	}
	if id > 0x3FF {
		return fmt.Errorf("packet id %d: at most 1023", id)
	}
	raw := append(binary.AppendUvarint(nil, uint64(id)), payload...)
	if toClient {
		return s.writeClient(raw)
	}
	s.mu.Lock()
	l, busy := s.cur, s.transfer != nil || s.hold != nil
	s.mu.Unlock()
	if l == nil || busy {
		return errors.New("the player is between servers")
	}
	out, err := l.rw.rewrite(raw, false, s.pool)
	if err != nil {
		return err
	}
	return l.c.WritePackets([][]byte{out})
}

// Plugins' forms have ids of their own; a response with one never reaches a server.
const (
	pluginFormBase = 0x7AD00000
	pluginFormMask = 0xFFF00000
)

type formKey struct {
	s  *switchSession
	id uint32
}

var (
	pluginForms   sync.Map // formKey -> chan []byte
	pluginFormSeq atomic.Uint32
)

func isPluginForm(id uint32) bool { return id&pluginFormMask == pluginFormBase }

// formTimeout is how long a form may stay unanswered.
const formTimeout = 10 * time.Minute

// Form shows a player a form (Bedrock's form JSON) and waits for the answer: nil when they closed it.
func (n *Network) Form(xuid string, form json.RawMessage) (json.RawMessage, error) {
	s, err := n.relayed(xuid)
	if err != nil {
		return nil, err
	}
	key := formKey{s, pluginFormBase | pluginFormSeq.Add(1)&^uint32(pluginFormMask)}
	answer := make(chan []byte, 1)
	pluginForms.Store(key, answer)
	defer pluginForms.Delete(key)
	s.sendClient(&packet.ModalFormRequest{FormID: key.id, FormData: form})
	select {
	case b, ok := <-answer:
		if !ok {
			return nil, errors.New("the player left")
		}
		return b, nil
	case <-s.ctx.Done():
		return nil, errors.New("the player left")
	case <-time.After(formTimeout):
		return nil, errors.New("the form was not answered")
	}
}

func (s *switchSession) pluginFormResponse(pk *packet.ModalFormResponse) {
	v, ok := pluginForms.LoadAndDelete(formKey{s, pk.FormID})
	if !ok {
		return
	}
	var out []byte
	if data, has := pk.ResponseData.Value(); has && json.Valid(data) && strings.TrimSpace(string(data)) != "null" {
		out = data
	}
	v.(chan []byte) <- out
}
