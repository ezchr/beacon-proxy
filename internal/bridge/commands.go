package bridge

import (
	"math"
	"slices"
	"strings"

	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// The relay's own commands for players on a Network, handled before their server sees them:
//
//	/server [name]                 list the servers, or move to one
//	/ping [player|@a|@r|...]       your ping or other players' (anyone; see ping.go)
//	/beacon broadcast [on|off|status] [world]  list worlds in the Friends tab or take them off (admins)
//	/beacon open|close|status      let everyone join, or only staff (admins)
//
// They are added to the command list every server sends, so they autocomplete everywhere. A
// /server name that isn't one of the relay's servers goes on to the server (Velocity has its own).

// geyserPlayerSubcommands are the /geyser subcommands every player may use (Geyser's permission
// defaults); geyserAdminSubcommands are added for the relay's admins.
var (
	geyserPlayerSubcommands = []string{"advancements", "statistics", "settings", "options", "tooltips", "quickactions", "offhand", "ping", "help"}
	geyserAdminSubcommands  = []string{"list", "reload", "dump", "version", "connectiontest", "gamerules", "nethernet", "extensions"}
)

// hiddenForPlayers are command names left out of non-admins' command lists: Velocity's LuckPerms
// command and its click-callback command, which players have no use for.
var hiddenForPlayers = map[string]bool{"lpv": true, "luckpermsvelocity": true, "velocity:callback": true}

// injectCommands adds the relay's commands to a server's command list.
func (s *switchSession) injectCommands(raw, payload []byte) []byte {
	var pk packet.AvailableCommands
	if decodeInto(&pk, payload) != nil {
		return raw
	}
	changed := false
	if !s.isAdmin() {
		// Proxy-internal commands Velocity adds for everyone; only admins need to see them.
		kept := pk.Commands[:0]
		for _, c := range pk.Commands {
			if hiddenForPlayers[c.Name] {
				changed = true
				continue
			}
			kept = append(kept, c)
		}
		pk.Commands = kept
	}
	have, theirs := map[string]bool{}, map[string]protocol.Command{}
	for _, c := range pk.Commands {
		have[c.Name] = true
		theirs[c.Name] = c
	}
	if s.javaProxied() {
		// Behind a Java proxy, /server, /send and /glist are the proxy's (inprocess.go).
		have["server"], have["send"], have["glist"] = true, true, true
	}
	// /geyser reaches Bedrock without its subcommands (Geyser registers it on Velocity as a plain
	// command): give it the ones this player may use, so they are suggested.
	for i, c := range pk.Commands {
		if c.Name != "geyser" {
			continue
		}
		subs := geyserPlayerSubcommands
		if s.isAdmin() {
			subs = append(append([]string(nil), subs...), geyserAdminSubcommands...)
		}
		e := protocol.CommandEnum{Type: "BeaconGeyser"}
		for _, v := range subs {
			idx := slices.Index(pk.EnumValues, v)
			if idx < 0 {
				idx = len(pk.EnumValues)
				pk.EnumValues = append(pk.EnumValues, v)
			}
			e.ValueIndices = append(e.ValueIndices, uint32(idx))
		}
		pk.Enums = append(pk.Enums, e)
		pk.Commands[i].Overloads = []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{
			{Name: "subcommand", Type: protocol.CommandArgValid | protocol.CommandArgEnum | uint32(len(pk.Enums)-1), Optional: true},
		}}}
		changed = true
	}
	enum := func(name string, values []string) uint32 {
		e := protocol.CommandEnum{Type: name}
		for _, v := range values {
			i := slices.Index(pk.EnumValues, v)
			if i < 0 {
				i = len(pk.EnumValues)
				pk.EnumValues = append(pk.EnumValues, v)
			}
			e.ValueIndices = append(e.ValueIndices, uint32(i))
		}
		pk.Enums = append(pk.Enums, e)
		return uint32(len(pk.Enums) - 1)
	}
	added := false
	serverOverloads := func() []protocol.CommandOverload {
		servers := enum("BeaconServer", s.n.serverNamesFor(s.id.XUID)) // closed servers only for their players
		return []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{
			{Name: "server", Type: protocol.CommandArgValid | protocol.CommandArgEnum | servers, Optional: true},
		}}}
	}
	if !have["server"] {
		pk.Commands = append(pk.Commands, protocol.Command{
			Name: "server", Description: "Move to another server of this network", AliasesOffset: math.MaxUint32,
			Overloads: serverOverloads(),
		})
		added = true
	} else if !s.javaProxied() {
		// A server behind Velocity already lists Velocity's /server, whose server names Java
		// clients get as they type, which Bedrock can't: the relay answers /server itself, so its
		// list of servers replaces Velocity's options.
		for i, c := range pk.Commands {
			if c.Name == "server" {
				pk.Commands[i].Overloads = serverOverloads()
				added = true
			}
		}
	}
	// /ping for everyone: the relay answers it (ping.go), so its form replaces a server's own.
	pingDone := false
	for i, c := range pk.Commands {
		if c.Name == "ping" {
			pk.Commands[i].Description = "Show your ping or another player's"
			pk.Commands[i].Overloads = s.pingOverloads(enum)
			pingDone = true
		}
	}
	if !pingDone {
		pk.Commands = append(pk.Commands, protocol.Command{
			Name: "ping", Description: "Show your ping or another player's", AliasesOffset: math.MaxUint32,
			Overloads: s.pingOverloads(enum),
		})
	}
	added = true
	if (s.isAdmin() || s.moderator()) && !have["glist"] { // moderators may see who is where
		pk.Commands = append(pk.Commands, protocol.Command{
			Name: "glist", Description: "List the players on every server", AliasesOffset: math.MaxUint32,
			Overloads: []protocol.CommandOverload{{}},
		})
		added = true
	}
	if s.isAdmin() && !have["send"] {
		groups := enum("BeaconSendGroup", []string{"all", "current"})
		servers := enum("BeaconSendServer", s.n.ServerNames())
		server := protocol.CommandParameter{Name: "server", Type: protocol.CommandArgValid | protocol.CommandArgEnum | servers}
		pk.Commands = append(pk.Commands, protocol.Command{
			Name: "send", Description: "Move players to another server", AliasesOffset: math.MaxUint32,
			Overloads: []protocol.CommandOverload{
				// A player (the client suggests who is online), or everyone / everyone on your server.
				{Parameters: []protocol.CommandParameter{{Name: "player", Type: protocol.CommandArgValid | protocol.CommandArgTypeTarget}, server}},
				{Parameters: []protocol.CommandParameter{{Name: "who", Type: protocol.CommandArgValid | protocol.CommandArgEnum | groups}, server}},
			},
		})
		added = true
	}
	// A server may have a /beacon of its own: the relay answers /beacon, so its full form replaces the
	// server's.
	if s.isAdmin() {
		names := []string{"open", "close", "status"}
		if ReloadHook != nil {
			names = append([]string{"reload"}, names...)
		}
		// Every overload starts with the same enum of all the subcommands: a Bedrock client given
		// overloads that start with different enums suggests from one of them only.
		if s.n.Listing != nil {
			names = append(names, "broadcast")
		}
		actions := enum("BeaconAction", names)
		first := func(optional bool) protocol.CommandParameter {
			return protocol.CommandParameter{Name: "action", Type: protocol.CommandArgValid | protocol.CommandArgEnum | actions, Optional: optional}
		}
		overloads := []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{first(true)}}}
		if targets := reloadTargets(); len(targets) > 0 {
			// /beacon reload [plugins|<plugin>]
			overloads = append(overloads, protocol.CommandOverload{Parameters: []protocol.CommandParameter{
				first(false),
				{Name: "plugins", Type: protocol.CommandArgValid | protocol.CommandArgEnum | enum("BeaconReloadTarget", append([]string{"plugins"}, targets...)), Optional: true},
			}})
		}
		if s.n.Listing != nil {
			states := enum("BeaconBroadcast", []string{"on", "off", "status"})
			worlds := enum("BeaconBroadcastWorld", s.n.Listing.Worlds())
			overloads = append(overloads, protocol.CommandOverload{Parameters: []protocol.CommandParameter{
				first(false),
				{Name: "state", Type: protocol.CommandArgValid | protocol.CommandArgEnum | states, Optional: true},
				{Name: "world", Type: protocol.CommandArgValid | protocol.CommandArgEnum | worlds, Optional: true},
			}})
		}
		beaconCmd := protocol.Command{
			Name: "beacon", Description: "Beacon Proxy: open or close to players, the Friends-tab broadcast, reload", AliasesOffset: math.MaxUint32,
			Overloads: overloads,
		}
		replaced := false
		for k, c := range pk.Commands {
			if c.Name == "beacon" {
				beaconCmd.AliasesOffset = c.AliasesOffset
				pk.Commands[k] = beaconCmd
				replaced = true
			}
		}
		if !replaced {
			pk.Commands = append(pk.Commands, beaconCmd)
		}
		added = true
	}
	if s.isAdmin() || s.moderator() {
		s.injectModeration(&pk, enum)
		added = true
	}
	if h := pluginHooks(); h != nil {
		// Beacon's commands that a plugin replaces go; the server's own form comes back for players
		// who may not use the plugin's.
		kept := pk.Commands[:0]
		for _, c := range pk.Commands {
			if h.OwnsCommand(c.Name) {
				var ok bool
				if c, ok = theirs[c.Name]; !ok {
					continue
				}
			}
			kept = append(kept, c)
		}
		pk.Commands = kept
	}
	if s.addPluginCommands(&pk, enum) {
		added = true
	}
	if !added && !changed {
		return raw
	}
	return encodePacket(&pk)
}

// ReloadHook reloads beacon.toml and the plugins and describes what changed (/beacon reload
// [plugins|<plugin>]); set by the program. A plugin with a staged <executable>.new is updated;
// "plugins" restarts every plugin, a plugin's name restarts that one.
var ReloadHook func(target string) []string

// ReloadPluginNames lists the plugins /beacon reload can name; set by the program.
var ReloadPluginNames func() []string

func reloadTargets() []string {
	if ReloadPluginNames == nil {
		return nil
	}
	return ReloadPluginNames()
}

// player reports whether the session acts as a player, with a player's permissions: one in game,
// or a plugin's player (pluginplayers.go). The console's and the Java proxy's stand-ins do not.
func (s *switchSession) player() bool { return s.reply == nil || s.pp != nil }

func (s *switchSession) isAdmin() bool {
	return s.n.IsAdmin(s.id.XUID, s.id.DisplayName)
}

// handleCommand runs a relay command and reports whether it was one (so it must not reach the server).
func (s *switchSession) handleCommand(line string) bool {
	fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "/"))
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(fields[0]) {
	case "server":
		if left := CombatLeft(s.id.XUID); len(fields) > 1 && left > 0 && !s.isAdmin() {
			s.message(combatServerMessage, int(left.Seconds())+1)
			return true
		}
		if len(fields) == 1 {
			cur := s.serverName()
			var names []string
			for _, sc := range s.n.conf().servers {
				n := sc.Name
				if !sc.Allows(s.id.XUID) && !strings.EqualFold(n, cur) {
					continue // a closed server, listed only for its players
				}
				if strings.EqualFold(n, cur) {
					n = "<green>" + n + "</green>"
				} else if s.pp == nil && !sc.Accepts(s.proto) {
					n += " <grey>(not on " + proxy.VersionName(s.proto) + " yet)</grey>"
				}
				names = append(names, n)
			}
			s.message("<yellow>You are on %s. Servers: %s. Use /server <name>.</yellow>", cur, strings.Join(names, ", "))
			return true
		}
		server := s.n.server(fields[1])
		if server == nil {
			return false // maybe the server's own /server (Velocity)
		}
		if err := s.requestSwitch(*server, ""); err != nil {
			s.message("<red>%s</red>", err)
		}
		return true
	case "ping":
		return s.pingCommand(fields[1:])
	case "glist":
		if !s.isAdmin() && !s.moderator() {
			return false // the server's own /glist, if it has one
		}
		for _, line := range s.n.GList() {
			s.message("<yellow>%s</yellow>", line)
		}
		return true
	case "send":
		if !s.isAdmin() {
			return false
		}
		if len(fields) != 3 {
			s.message("<red>Usage: /send <player|all|current> <server></red>")
			return true
		}
		who := fields[1]
		if strings.EqualFold(who, "current") {
			who = "current:" + s.serverName()
		}
		moved, err := s.n.Send(who, fields[2])
		if err != nil {
			s.message("<red>%s</red>", err)
			return true
		}
		s.message("<green>Moving %d player(s) to %s.</green>", moved, fields[2])
		return true
	case "beacon":
		if !s.isAdmin() {
			return false
		}
		sub := "status"
		if len(fields) > 1 {
			sub = strings.ToLower(fields[1])
		}
		switch sub {
		case "reload":
			if ReloadHook == nil {
				s.message("<red>Reload isn't available here.</red>")
				return true
			}
			target := ""
			if len(fields) > 2 {
				target = fields[2]
			}
			report := func() {
				for _, line := range ReloadHook(target) {
					s.message("<yellow>%s</yellow>", line)
				}
			}
			if s.reply != nil { // a command run for someone else (a plugin's player): answer in the call
				report()
				break
			}
			// A plugin restart waits seconds for the plugin: answer when it is done, off this
			// player's packet loop.
			s.message("<yellow>Reloading...</yellow>")
			go report()
		case "broadcast":
			if s.n.Listing == nil {
				s.message("<red>There is no Friends-tab broadcast to switch.</red>")
				return true
			}
			return s.handleCommand(strings.Join(fields[1:], " "))
		case "open", "close":
			s.n.Log.Info("network: opened or closed by a player", "player", s.id.DisplayName, "closed", sub == "close")
			if sub == "close" {
				kicked, err := s.n.Close("§cThe server is closed right now: only staff can join.")
				if err != nil {
					s.message("<red>Could not close: %s</red>", err)
					return true
				}
				s.message("<yellow>Closed: only admins and moderators can join now. %d player(s) who aren't staff were sent off. /beacon open lets everyone in again.</yellow>", kicked)
			} else {
				if err := s.n.Open(); err != nil {
					s.message("<red>Could not open: %s</red>", err)
					return true
				}
				s.message("<green>Open: everyone can join again.</green>")
			}
		case "status":
			if _, closed := Closed(); closed {
				s.message("<yellow>Closed: only admins and moderators can join.</yellow>")
			} else {
				s.message("<green>Open: everyone can join.</green>")
			}
			if s.n.Listing != nil {
				return s.handleCommand("broadcast status")
			}
		default:
			s.message("<red>Usage: /beacon [open|close|status], /beacon reload [plugins|<plugin>], /beacon broadcast [on|off|status] [world]</red>")
		}
		return true
	case "broadcast":
		if s.n.Listing == nil {
			return false
		}
		if s.player() && !s.isAdmin() { // a stand-in (RunBroadcast) was let through by the Java proxy
			s.message("<red>You don't have permission to use this command.</red>")
			return true
		}
		arg := "status"
		if len(fields) > 1 {
			arg = strings.ToLower(fields[1])
		}
		world := ""
		if len(fields) > 2 {
			world = fields[2]
		}
		switch arg {
		case "on", "off":
			var err error
			if world != "" {
				err = s.n.Listing.SetWorld(world, arg == "on")
			} else {
				err = s.n.Listing.Set(arg == "on")
			}
			if err != nil {
				s.message("<red>Could not switch the broadcast %s: %s</red>", arg, err)
				return true
			}
			s.n.Log.Info("network: broadcast switched by a player", "player", s.id.DisplayName, "on", arg == "on", "world", world)
			fallthrough
		case "status":
			for _, w := range s.n.Listing.Worlds() {
				if s.n.Listing.WorldOn(w) {
					s.message("<green>%s: listed in the Friends tab.</green>", w)
				} else {
					s.message("<yellow>%s: not listed (players already in stay, direct IP still works).</yellow>", w)
				}
			}
		default:
			s.message("<red>Usage: /beacon broadcast [on|off|status] [world]</red>")
		}
		return true
	}
	return false
}
