package bridge

import (
	"math"
	"slices"
	"strconv"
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
		// The client shows an enum's name in the hint, so names are words a player reads. Each name
		// means one list of values: the same list is reused, another list gets a number.
		for n := 2; ; n++ {
			i := slices.IndexFunc(pk.Enums, func(o protocol.CommandEnum) bool { return o.Type == e.Type })
			if i < 0 {
				break
			}
			if slices.Equal(pk.Enums[i].ValueIndices, e.ValueIndices) {
				return uint32(i)
			}
			e.Type = name + strconv.Itoa(n)
		}
		pk.Enums = append(pk.Enums, e)
		return uint32(len(pk.Enums) - 1)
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
		list := enum("Subcommand", subs)
		pk.Commands[i].Overloads = []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{
			{Name: "subcommand", Type: protocol.CommandArgValid | protocol.CommandArgEnum | list, Optional: true},
		}}}
		changed = true
	}
	added := false
	serverOverloads := func() []protocol.CommandOverload {
		servers := nameList(&pk, "server", s.n.serverNamesFor(s.id.XUID)) // closed servers only for their players
		return []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{
			{Name: "server", Type: protocol.CommandArgValid | servers, Optional: true},
		}}}
	}
	// Behind a Java proxy /server is the proxy's. Otherwise the relay answers it itself, also where
	// the server lists Velocity's, whose server names Bedrock can't ask for as Java clients do.
	if !s.javaProxied() {
		putCommand(&pk, protocol.Command{
			Name: "server", Description: "Move to another server of this network", AliasesOffset: math.MaxUint32,
			Overloads: serverOverloads(),
		})
	}
	// /ping for everyone: the relay answers it (ping.go), so its form replaces a server's own.
	putCommand(&pk, protocol.Command{
		Name: "ping", Description: "Show your ping or another player's", AliasesOffset: math.MaxUint32,
		Overloads: s.pingOverloads(),
	})
	added = true
	if (s.isAdmin() || s.moderator()) && !have["glist"] { // moderators may see who is where
		pk.Commands = append(pk.Commands, protocol.Command{
			Name: "glist", Description: "List the players on every server", AliasesOffset: math.MaxUint32,
			Overloads: []protocol.CommandOverload{{}},
		})
		added = true
	}
	if s.isAdmin() && !have["send"] {
		groups := enum("Group", []string{"all", "current"})
		server := protocol.CommandParameter{Name: "server", Type: protocol.CommandArgValid | nameList(&pk, "server", s.n.ServerNames())}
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
		// Each form of the command starts with its own list of words, so that after "reload" only
		// reload's options are suggested and after "broadcast" only the broadcast's.
		word := func(name string, optional bool, values ...string) protocol.CommandParameter {
			return protocol.CommandParameter{Name: "action", Type: protocol.CommandArgValid | protocol.CommandArgEnum | enum(name, values), Optional: optional}
		}
		overloads := []protocol.CommandOverload{{Parameters: []protocol.CommandParameter{word("Action", true, "open", "close", "status")}}}
		if ReloadHook != nil {
			// /beacon reload [plugins|<plugin>]
			reload := []protocol.CommandParameter{word("Reload", false, "reload")}
			if targets := reloadTargets(); len(targets) > 0 {
				reload = append(reload, protocol.CommandParameter{Name: "plugins", Type: protocol.CommandArgValid | nameList(&pk, "plugin", append([]string{"plugins"}, targets...)), Optional: true})
			}
			overloads = append(overloads, protocol.CommandOverload{Parameters: reload})
		}
		if s.n.Listing != nil {
			states := enum("State", []string{"on", "off", "status"})
			worlds := nameList(&pk, "world", s.n.Listing.Worlds())
			overloads = append(overloads, protocol.CommandOverload{Parameters: []protocol.CommandParameter{
				word("Broadcast", false, "broadcast"),
				{Name: "state", Type: protocol.CommandArgValid | protocol.CommandArgEnum | states, Optional: true},
				{Name: "world", Type: protocol.CommandArgValid | worlds, Optional: true},
			}})
		}
		putCommand(&pk, protocol.Command{
			Name: "beacon", Description: "Beacon Proxy: open or close to players, the Friends-tab broadcast, reload", AliasesOffset: math.MaxUint32,
			Overloads: overloads,
		})
		added = true
	}
	if s.isAdmin() || s.moderator() {
		s.injectModeration(&pk)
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

// putCommand puts a command in the list, in place of one of the same name. Nothing of the replaced
// entry is kept: the client hides a command from players below its permission level, and its
// aliases would lead to it.
func putCommand(pk *packet.AvailableCommands, c protocol.Command) {
	if i := slices.IndexFunc(pk.Commands, func(o protocol.Command) bool { return o.Name == c.Name }); i >= 0 {
		pk.Commands[i] = c
		return
	}
	pk.Commands = append(pk.Commands, c)
}

// nameList adds a list of names (players, servers, worlds, plugins) to a command list and returns
// the type of a parameter that suggests them. It is a soft enum: the client shows a value of an
// ordinary enum that has a capital letter in it as "default". Other names can still be typed.
func nameList(pk *packet.AvailableCommands, name string, values []string) uint32 {
	unique := name
	for n := 2; ; n++ {
		i := slices.IndexFunc(pk.DynamicEnums, func(e protocol.DynamicEnum) bool { return e.Type == unique })
		if i < 0 {
			break
		}
		if slices.Equal(pk.DynamicEnums[i].Values, values) {
			return protocol.CommandArgSoftEnum | uint32(i)
		}
		unique = name + strconv.Itoa(n)
	}
	pk.DynamicEnums = append(pk.DynamicEnums, protocol.DynamicEnum{Type: unique, Values: values})
	return protocol.CommandArgSoftEnum | uint32(len(pk.DynamicEnums)-1)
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
	fields := splitCommand(line)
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
			_, rest, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "/"), " ") // its quotes kept
			return s.handleCommand(strings.TrimSpace(rest))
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
			world = strings.Join(fields[2:], " ")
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
