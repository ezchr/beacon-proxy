package bridge

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/text"
)

// Plugin players: players a plugin brings onto the network itself (Delta's Java players, plugin
// API 2). They never pass through the relay: the plugin dials the servers and reports who joins,
// leaves and moves, so they are in /glist and /players, and staff reach them with /kick, /ban,
// /mute and /send, which Beacon carries out by asking the plugin (PluginActions). Their commands
// and chat come to Beacon first (RunPluginCommand, PluginChat), with the same permission checks a
// Bedrock player gets: staff by XUID (admins and moderators in beacon.toml).

// PluginPlayer is a player a plugin reported.
type PluginPlayer struct {
	XUID, Name, UUID, Server, Address string
	Plugin                            string
	Since                             time.Time
}

// PluginActions carries out Beacon's actions on plugin players; set by the program.
type PluginActions interface {
	Kick(xuid, reason string) error
	Message(xuid string, lines ...string) error
	Move(xuid, server string) error
}

// PluginPlayerActions is the program's PluginActions; nil: no plugin players.
var PluginPlayerActions PluginActions

var (
	pluginPlayersMu sync.Mutex
	pluginPlayers   = map[string]*PluginPlayer{} // by XUID
)

// pluginPlayerWorld is the World of plugin players.
const pluginPlayerWorld = "Java"

// PluginLogin returns why a plugin's player may not join server, if so: the checks a Bedrock
// player gets at the relay (closed network, bans, allowed-xuids, the server's allowed list).
// allow is beacon.toml's allowed-xuids check (nil: everyone).
func (n *Network) PluginLogin(xuid, name, ip, server string, allow func(string) bool) (string, bool) {
	return n.pluginLogin(xuid, name, ip, server, allow, false)
}

// PluginLoginBehindProxy is PluginLogin for a player who came through a Java proxy (Velocity) that
// checks bans itself (it can ask Beacon's control API): everything but the ban check.
func (n *Network) PluginLoginBehindProxy(xuid, name, ip, server string, allow func(string) bool) (string, bool) {
	return n.pluginLogin(xuid, name, ip, server, allow, true)
}

func (n *Network) pluginLogin(xuid, name, ip, server string, allow func(string) bool, proxied bool) (string, bool) {
	if xuid == "" {
		return "Beacon needs the player's XUID.", true
	}
	if allow != nil && !allow(xuid) {
		return "You are not allowed to join this server.", true
	}
	if msg, closed := Closed(); closed && !n.isStaff(xuid, name) {
		return msg, true
	}
	if msg, banned := n.refuseLogin(xuid, name, publicAddress(ip)); banned && !proxied {
		return msg, true
	}
	if s := n.server(server); s != nil && !s.Allows(xuid) {
		return closedServerMessage, true
	}
	return "", false
}

// PluginPlayerJoin notes a plugin's player as on server.
func (n *Network) PluginPlayerJoin(p PluginPlayer) {
	if p.Since.IsZero() {
		p.Since = time.Now()
	}
	pluginPlayersMu.Lock()
	_, had := pluginPlayers[p.XUID]
	pluginPlayers[p.XUID] = &p
	pluginPlayersMu.Unlock()
	if h := pluginHooks(); h != nil && !had {
		h.Joined(n.infoOfPlugin(p))
	}
}

// PluginPlayerLeave forgets a plugin's player.
func (n *Network) PluginPlayerLeave(xuid string) {
	pluginPlayersMu.Lock()
	p := pluginPlayers[xuid]
	delete(pluginPlayers, xuid)
	pluginPlayersMu.Unlock()
	if h := pluginHooks(); h != nil && p != nil {
		h.Left(n.infoOfPlugin(*p))
	}
}

// PluginPlayerSwitch notes a plugin's player on another server.
func (n *Network) PluginPlayerSwitch(xuid, server string) bool {
	pluginPlayersMu.Lock()
	p, ok := pluginPlayers[xuid]
	if !ok {
		pluginPlayersMu.Unlock()
		return false
	}
	from := p.Server
	p.Server = server
	now := *p
	pluginPlayersMu.Unlock()
	if h := pluginHooks(); h != nil && from != server {
		h.Switched(n.infoOfPlugin(now), from)
	}
	return true
}

// publicAddress is the ip of a player's address (ip or ip:port), "" for one that says nothing about
// them: they came through a program on this machine.
func publicAddress(addr string) string {
	ip := net.ParseIP(hostOf(addr))
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	return ip.String()
}

// pluginPlayer is the plugin player of xuid.
func pluginPlayer(xuid string) (PluginPlayer, bool) {
	pluginPlayersMu.Lock()
	defer pluginPlayersMu.Unlock()
	if p, ok := pluginPlayers[xuid]; ok {
		return *p, true
	}
	return PluginPlayer{}, false
}

// pluginPlayerList are the plugin players, in no order.
func pluginPlayerList() []PluginPlayer {
	pluginPlayersMu.Lock()
	defer pluginPlayersMu.Unlock()
	out := make([]PluginPlayer, 0, len(pluginPlayers))
	for _, p := range pluginPlayers {
		out = append(out, *p)
	}
	return out
}

// pluginMessage shows a plugin player a line in Beacon's colour tags.
func pluginMessage(xuid, format string, a ...any) {
	if PluginPlayerActions != nil {
		_ = PluginPlayerActions.Message(xuid, text.Colourf(format, a...))
	}
}

// pluginKick disconnects a plugin player.
func pluginKick(xuid, reason string) bool {
	return PluginPlayerActions != nil && PluginPlayerActions.Kick(xuid, reason) == nil
}

// movePlugin moves a plugin player to server, with the checks a move of a Bedrock player gets.
func (n *Network) movePlugin(xuid string, server ServerConfig) error {
	p, ok := pluginPlayer(xuid)
	if !ok {
		return errors.New("not online")
	}
	if !server.Allows(xuid) {
		return errors.New(closedServerMessage)
	}
	if strings.EqualFold(p.Server, server.Name) {
		return fmt.Errorf("already on %s", server.Name)
	}
	if PluginPlayerActions == nil {
		return errors.New("no plugin to move them")
	}
	return PluginPlayerActions.Move(xuid, server.Name)
}

// staffPluginPlayers are the plugin players who are admins (or moderators, with mods).
func (n *Network) staffPluginPlayers(mods bool) []PluginPlayer {
	var out []PluginPlayer
	for _, p := range pluginPlayerList() {
		if n.IsAdmin(p.XUID, p.Name) || mods && isModerator(p.XUID, p.Name) {
			out = append(out, p)
		}
	}
	return out
}

// pluginSession is a stand-in session that runs commands as a plugin's player: like the player
// in game, with their permissions, and what it says goes back as lines with § colours.
func (n *Network) pluginSession(p PluginPlayer, say func(string)) *switchSession {
	s := &switchSession{n: n, reply: say, pp: &p}
	s.id.XUID, s.id.DisplayName = p.XUID, p.Name
	return s
}

// RunPluginCommand runs a command line (without the /) a plugin's player typed. handled is false
// for one Beacon does not answer, which the plugin sends on to the server.
func (n *Network) RunPluginCommand(xuid, line string) (handled bool, lines []string, err error) {
	p, ok := pluginPlayer(xuid)
	if !ok {
		return false, nil, errors.New("no such player")
	}
	s := n.pluginSession(p, func(l string) { lines = append(lines, l) })
	if h := pluginHooks(); h != nil {
		out, ok := h.Command(s.playerInfo(), "/"+line)
		if !ok {
			return true, lines, nil
		}
		line = strings.TrimPrefix(out, "/")
	}
	if s.mutedCommand(line) || !pluginOwns(line) && (s.handleModeration(line) || s.handleCommand(line)) {
		s.noteStaffCommand(line)
		return true, lines, nil
	}
	if h := pluginHooks(); h != nil && h.RunCommand(s.playerInfo(), "/"+line, func(l string) { _ = n.Say(xuid, l) }) {
		return true, lines, nil
	}
	return false, nil, nil
}

// PluginChat checks a chat line of a plugin's player before it goes to their server: refused while
// they are muted.
func (n *Network) PluginChat(xuid, message string) (allow bool, lines []string, err error) {
	p, ok := pluginPlayer(xuid)
	if !ok {
		return false, nil, errors.New("no such player")
	}
	s := n.pluginSession(p, func(l string) { lines = append(lines, l) })
	if s.mutedNow() {
		return false, lines, nil
	}
	if h := pluginHooks(); h != nil {
		// The plugin sends its own line on: it can be stopped here, not changed.
		if _, ok := h.Chat(s.playerInfo(), message); !ok {
			return false, nil, nil
		}
	}
	return true, nil, nil
}

// PluginCommand is one of Beacon's commands for a plugin's player.
type PluginCommand struct {
	Name, Description, Usage string
	// Check: Beacon only refuses it while the player is muted; otherwise it goes to the server.
	Check bool
}

// PluginCommands are Beacon's commands the player of xuid may use ("" for everyone's).
func (n *Network) PluginCommands(xuid string) []PluginCommand {
	name := ""
	if p, ok := pluginPlayer(xuid); ok {
		name = p.Name
	}
	admin := xuid != "" && n.IsAdmin(xuid, name)
	mod := !admin && xuid != "" && isModerator(xuid, name)
	out := []PluginCommand{
		{Name: "server", Description: "Move to another server of this network", Usage: "/server [name]"},
	}
	if admin || mod {
		out = append(out, PluginCommand{Name: "glist", Description: "List the players on every server", Usage: "/glist"})
	}
	if (admin || mod) && !moderationOff.Load() {
		for _, c := range []PluginCommand{
			{Name: "kick", Description: "Disconnect a player", Usage: "/kick <player> [reason]"},
			{Name: "ban", Description: "Ban a player", Usage: "/ban <player> [time] [reason]"},
			{Name: "unban", Description: "Lift a ban", Usage: "/unban <player>"},
			{Name: "mute", Description: "Mute a player", Usage: "/mute <player> [time] [reason]"},
			{Name: "unmute", Description: "Lift a mute", Usage: "/unmute <player>"},
			{Name: "banlist", Description: "List the bans", Usage: "/banlist"},
			{Name: "mutelist", Description: "List the mutes", Usage: "/mutelist"},
		} {
			out = append(out, c)
		}
		if admin {
			out = append(out,
				PluginCommand{Name: "banip", Description: "Ban an address", Usage: "/banip <player|ip> [time] [reason]"},
				PluginCommand{Name: "unbanip", Description: "Lift an address ban", Usage: "/unbanip <player|ip>"})
		}
	}
	if admin {
		out = append(out,
			PluginCommand{Name: "send", Description: "Move players to another server", Usage: "/send <player|all|current> <server>"},
			PluginCommand{Name: "beacon", Description: "Open or close the network, reload", Usage: "/beacon [open|close|status|reload]"})
		if n.Listing != nil {
			out = append(out, PluginCommand{Name: "broadcast", Description: "The Friends-tab broadcast", Usage: "/broadcast [on|off|status] [world]"})
		}
	}
	out = slices.DeleteFunc(out, func(c PluginCommand) bool { return pluginOwns(c.Name) })
	if h := pluginHooks(); h != nil && xuid != "" {
		if p, ok := pluginPlayer(xuid); ok {
			for _, c := range h.Commands(n.infoOfPlugin(p)) {
				out = append(out, PluginCommand{Name: c.Name, Description: c.Description, Usage: "/" + c.Name})
			}
		}
	}
	for _, c := range slices.Sorted(mapKeys(mutedCommands)) {
		out = append(out, PluginCommand{Name: c, Check: true})
	}
	return out
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// PluginComplete suggests values for the last argument of line (without the /), for one of
// Beacon's commands the player of xuid may use.
func (n *Network) PluginComplete(xuid, line string) []string {
	fields := strings.Fields(line)
	if strings.HasSuffix(line, " ") || len(fields) == 0 {
		fields = append(fields, "")
	}
	if len(fields) < 2 || pluginOwns(fields[0]) {
		return nil
	}
	cmd, arg, typed := strings.ToLower(fields[0]), len(fields)-1, fields[len(fields)-1]
	allowed := false
	for _, c := range n.PluginCommands(xuid) {
		allowed = allowed || (c.Name == cmd && !c.Check)
	}
	if !allowed {
		return nil
	}
	var vals []string
	switch {
	case cmd == "server" && arg == 1:
		vals = n.serverNamesFor(xuid)
	case cmd == "send" && arg == 1:
		vals = append([]string{"all", "current"}, n.onlineNames()...)
	case cmd == "send" && arg == 2:
		vals = n.ServerNames()
	case cmd == "beacon" && arg == 1:
		vals = []string{"open", "close", "status", "reload", "broadcast"}
	case cmd == "broadcast" && arg == 1:
		vals = []string{"on", "off", "status"}
	case (cmd == "kick" || cmd == "ban" || cmd == "mute" || cmd == "banip") && arg == 1:
		vals = n.onlineNames()
	case (cmd == "unban" || cmd == "unmute") && arg == 1:
		m := n.moderation()
		list := m.Bans
		if cmd == "unmute" {
			list = m.Mutes
		}
		for _, e := range m.entries(list, time.Now()) {
			vals = append(vals, e.Name)
		}
		slices.Sort(vals)
	case (cmd == "ban" || cmd == "mute") && arg == 2:
		vals = []string{"30m", "12h", "1d", "7d", "perm"}
	}
	var out []string
	for _, v := range vals {
		if strings.HasPrefix(strings.ToLower(v), strings.ToLower(typed)) {
			out = append(out, v)
		}
	}
	return out
}
