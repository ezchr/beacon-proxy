# Plugins

A plugin adds to Beacon without being built into it: commands on every server, a lobby picker, a
queue, a chat filter, a join message, servers that come and go, or players from another game (Delta
brings in Java Edition).

**Plugins need `mode = "relay"`.** Without the relay, players leave Beacon as soon as they join, so
there is nothing for a plugin to work with: Beacon does not start plugins and says so in the log.

Each plugin is its own program, in any language. Beacon starts it, starts it again if it exits, and
stops it when Beacon stops. If a plugin crashes, nobody is disconnected.

- [Your first plugin](#your-first-plugin)
- [Installing and settings](#installing-and-settings)
- [Events](#events), [players](#players), [servers](#servers), [commands](#commands), [packets](#packets)
- [Bringing players in from another game](#bringing-players-in-from-another-game)
- [Updating and restarting](#updating-and-restarting-plugins)
- [The protocol](#the-protocol), for other languages than Go
- [Delta](https://github.com/ezchr/delta) (Java Edition players)

## Your first plugin

In Go, with the library in [`plugin/`](../plugin):

```go
package main

import "github.com/ezchr/beacon-proxy/plugin"

func main() {
	plugin.Main(func(b *plugin.Beacon) error {
		b.OnJoin(func(p *plugin.Player) {
			p.Message("§aWelcome, " + p.Name)
		})
		return b.Command(plugin.Command{Name: "hub", Description: "Back to the lobby",
			Run: func(c *plugin.Call) {
				if err := c.Player.Connect("lobby"); err != nil {
					c.Reply("§c" + err.Error())
				}
			}})
	})
}
```

Next to it, `plugin.toml`:

```toml
name = "hub"
version = "1.0.0"
api-version = 3
executable = "hub"
permissions = ["proxy"]
```

Build the program into `plugins/hub/`, put `plugin.toml` beside it and start Beacon. The log shows
`plugins: running` and `plugins: connected`. [`plugin/example`](../plugin/example) is a bigger one:
a server menu, a first server for Java players and a chat filter.

Set everything up in the function given to `plugin.Main`; Beacon hears about your events and commands
when it returns. Handlers run side by side, so guard what they share.

### Coming from Velocity or WaterdogPE

| There | Here |
|---|---|
| `LoginEvent` | `OnLogin` |
| `PlayerChooseInitialServerEvent` | `OnChooseServer` |
| `PostLoginEvent`, `PlayerLoginEvent` | `OnJoin` |
| `ServerPreConnectEvent`, `ServerTransferRequestEvent` | `OnBeforeSwitch` |
| `ServerConnectedEvent`, `TransferCompleteEvent` | `OnSwitch` |
| `KickedFromServerEvent`, a reconnect handler | `OnKicked` |
| `PlayerChatEvent`, `CommandExecuteEvent` | `OnChat`, `OnCommand` |
| `ProxyPingEvent`, `ProxyQueryEvent` | `OnServerList` |
| `player.createConnectionRequest(server)`, `player.connect(server)` | `p.Connect("name")` |
| `server.registerServer`, `registerServerInfo` | `b.AddServer` |
| packet handlers | `OnPackets`, `WatchPackets` |

## Installing and settings

```
beacon.toml
plugins/
  hub/
    plugin.toml      the manifest
    hub              the program
    data/            made by Beacon: the plugin's own files
```

A plugin in the folder runs unless `beacon.toml` turns it off:

```toml
[plugins]
# dir = "plugins"            # the plugins folder; this is the default

[plugins.hub]
# enabled = false            # keep it from running
# proxy = false              # take a permission away
greeting = "Hello"           # any other key is the plugin's own setting
```

The plugin reads its settings with `b.Config(&s)`. After `/beacon reload`, `OnConfig` runs if the
settings changed; a plugin without `OnConfig` gets them at its next start. `enabled`, permissions,
new plugin folders and removed ones are applied by the reload too.

### The manifest

```toml
name = "hub"                # letters, digits, - and _; the [plugins.<name>] table in beacon.toml
version = "1.0.0"
api-version = 3             # the plugin API version it was written for
description = "Back to the lobby"
executable = "hub"          # inside the plugin's folder; on Windows ".exe" is added if needed
args = []                   # optional
permissions = ["proxy"]
```

For a script, use `command` in place of `executable`: `command = ["python3", "main.py"]`. The program
is looked up in `PATH` and runs in the plugin's folder.

### Permissions

| Permission | What it allows |
|---|---|
| `proxy` | everything on this page up to "Bringing players in": events, players, servers, commands, packets, and Beacon's console |
| `inspect` | see each player's whole login and [everything that passes](#inspecting-players) between them and their server |
| `sign-logins` | log players in to your servers under any XUID (`OpenPlayer`, `login.sign`) |
| `players`, `commands` | for [bridges that log in to the servers themselves](#bridges-that-log-in-to-the-servers-themselves) |

A plugin gets what its manifest asks for unless `beacon.toml` sets that permission to `false`.

**Permissions are not a sandbox.** They decide what Beacon does for a plugin. The plugin is still a
program running as Beacon's user: it can read Beacon's files, its keys and account token included.
Only install plugins you trust, and let nobody else write to the `plugins` folder.

### Trying a plugin

`beacon -offline`, in a folder of its own with its own `beacon.toml`, runs plugins without signing in
to any account and without a door for Bedrock players. Players a plugin brings in are served in full,
so with Delta you can join with a Java client and try a plugin against test servers (RakNet, TCP or
Endstone forwarding).

## Events

| Library | Protocol name | When | What the plugin may do | Waits |
|---|---|---|---|---|
| `OnLoginCheck` | `login_check` | a login passed the Xbox check, before bans and `OnLogin` (permission `inspect`) | `Deny(message)` | 5 s |
| `OnLoginRefused` | `login_refused` | Beacon refused a login that `OnLoginCheck` let through | | |
| `OnLogin` | `login` | a player wants to join, past Beacon's own checks | `Deny(message)` | 10 s |
| `OnChooseServer` | `choose_server` | before their first server | set `Server` | 10 s |
| `OnJoin` | `join` | they are on the network | | |
| `OnBeforeSwitch` | `before_switch` | before a move to another server | `Deny(message)`, change `Server` | 5 s |
| `OnSwitch` | `switch` | they arrived on another server | | |
| `OnKicked` | `kicked` | their server kicked them or went down | `MoveTo`, or `Disconnect` with a message | 5 s |
| `OnChat` | `chat` | a chat line, before the server gets it | change `Message`, `Cancelled` | 3 s |
| `OnCommand` | `command` | any command a player typed | change `Line`, `Cancelled` | 3 s |
| `OnServerList` | `server_list` | someone looks at Beacon in their server list | change what it shows | 1 s |
| `OnPackets` | `packet` | [packets](#packets) you asked for | `Drop`, `Replace` | 0.5 s |
| `OnLeave` | `leave` | they left | | |
| `OnConfig` | `config` | your settings changed | | |
| `OnServers` | `backends.changed` | Beacon's servers changed | | |
| `OnReload` | `reload` | someone reloaded Beacon: read your own files again | | |

"Waits" is how long Beacon waits for the answer. A plugin that is late or has crashed is passed over,
as if it had nothing to say, and the log says so.

With several plugins, the one with the higher `SetPriority` is asked first, and the next one sees its
changes. A refusal ends the round.

## Players

`b.Players()`, `b.Player("Steve")` and `b.PlayerByXUID(...)`; events bring theirs along. A `Player`
has the name, XUID, server, address, edition (`bedrock` or `java`), role (`admin`, `moderator` or
empty, from `beacon.toml`), game version, language, device and ping, as they were at that moment;
`Refresh` reads them again.

| | |
|---|---|
| `Message`, `ShowTitle`, `ActionBar`, `Toast` | show something |
| `Connect("pvp")` | move them to another server, as `/server` does |
| `Transfer("host:port")` | send them to another network; for a Java player, a Java server's address |
| `Kick("reason")` | disconnect them |
| `ShowMenu`, `Ask`, `ShowForm` | a menu, a yes/no question, a form; returns when they answered |
| `SendPacket`, `SendPacketToServer` | a packet to the game, or to their server |
| `b.Broadcast`, `b.BroadcastTo("pvp", ...)` | a line to everyone, or to one server |

```go
i, err := p.ShowMenu(plugin.Menu{Title: "Servers", Buttons: []plugin.Button{{Text: "PvP"}, {Text: "Survival"}}})
// i is -1 when they closed it
```

Players another plugin reports with `players.join` (a [bridge that logs in to the servers
itself](#bridges-that-log-in-to-the-servers-themselves)) do not pass through Beacon. They are listed
and can be messaged, moved and kicked; titles, forms and packets answer with error -32002.

## Servers

`b.Servers()` lists them with their player counts and `b.ServerUp("pvp")` asks one whether it answers.

```go
b.AddServer(plugin.Server{Name: "game-7", Address: "127.0.0.1:19150", Transport: "raknet"})
b.RemoveServer("game-7")
```

An added server works like one in `beacon.toml` (`/server`, `/send`, `Connect`) and stays through
reloads until the plugin removes it or Beacon stops. A name in `beacon.toml` can't be taken. Players
on a removed server stay until they move.

`b.Console("reload")` runs a console command and returns its lines.

## Commands

```go
b.Command(plugin.Command{
	Name: "queue", Description: "Join a queue", Aliases: []string{"q"},
	Params: []plugin.Param{{Name: "game", Type: "enum", Options: []string{"duels", "bedwars"}}},
	Run: func(c *plugin.Call) { c.Reply("§aYou are in line for " + c.Arg(0)) },
})
```

The command works on every server and the game completes it while the player types. Parameter types:
`string`, `text` (the rest of the line), `int`, `float`, `bool`, `player`, `server` and `enum`. The
types are for completion; check the arguments yourself. `Role: plugin.Moderator` or `plugin.Admin`
hides it from everyone else. `Forms` is for a command with more than one form.

A plugin's command replaces Beacon's (`/server`, `/glist`, `/ban`...) or a server's command of the
same name. When the plugin stops or removes it, the old one is back. Players without the command's
`Role` don't get Beacon's either: what they type goes to their server. Beacon's console keeps its own
commands, so a plugin's `/ban` can still use `b.Console("ban Steve 1d")`. Bans and mutes already made
keep working. A name another plugin has is refused. `Run` has a minute to finish; start a goroutine for
anything that waits for the player.

## Packets

```go
b.OnPackets(plugin.FromServer, []uint32{9}, func(e *plugin.PacketEvent) { ... e.Drop() })
```

`Payload` is the packet after its header, in the game version Beacon speaks; decode it with
gophertunnel or any other library. Each of these packets waits for your answer, so ask for few ids
and use `WatchPackets` when you only want to look. A plugin that takes longer than half a second for
one is not asked about packets for the next 5 seconds.

## Inspecting players

For plugins that judge how players play, such as an anticheat. It needs the permission `inspect`.

```go
b.OnLoginCheck(func(e *plugin.LoginCheckEvent) {
	if e.ClientData.DeviceModel == "" { e.Deny("Join with the game.") }
})

b.Inspect(plugin.Inspect{
	FromClient: []uint32{packet.IDPlayerAuthInput, packet.IDInventoryTransaction},
	FromServer: []uint32{packet.IDAddPlayer, packet.IDMovePlayer},
	Start: func(p *plugin.InspectedPlayer) *plugin.Inspector {
		return &plugin.Inspector{
			Client:   func(id uint32, payload []byte) bool { return true }, // false: the server never gets it
			Batch:    func(x plugin.Batch) {},                             // what the server sent, and its mark
			Answered: func(answer int64) {},                               // the game has handled that batch
			Close:    func() {},
		}
	},
})
```

- **You know what the player saw.** Beacon follows each batch with a mark, a latency request the game
  answers once it has handled everything before it. So you can tell where a mob was on the player's
  screen when they hit it. The answers never reach the server.
- **Servers don't wait.** Batches go to the player at once. The packets you ask for from the client wait
  for your answer, at most a quarter of a second; a plugin that is later is passed over for 5 seconds.
  With `WatchOnly` they don't wait either.
- One player's functions run in order; different players' run side by side.
- A plugin that starts while people play gets them with `Resumed`, and with the latest packets that set
  their own game mode, abilities, speed and effects.
- `b.Ban` and `b.Unban` use Beacon's bans. `b.Handle("name", handler)` answers `/name/...` on Beacon's
  control port, for other programs on the machine.

While such a plugin is down, players join and play unchecked. Beacon starts it again.

## Bringing players in from another game

A plugin can let in players that don't play Bedrock, the way Geyser does for Velocity: it takes
their connection, speaks Bedrock for them, and opens a connection into Beacon for each one. From
there Beacon treats them as any other player: bans, servers, switches, packs, chat, commands and
every other plugin's events. Needs `sign-logins`.

```go
conn, err := b.OpenPlayer(ctx, plugin.PlayerLogin{Name: "Steve", Address: "203.0.113.5:51000", Edition: "java"})
```

`conn` carries Bedrock packet batches without compression or encryption, the first with the player's
Login. gophertunnel can dial through it as it is. [`plugin/e2e_test.go`](../plugin/e2e_test.go) does
that from start to end.

Beacon trusts the XUID in that Login, and staff are known by XUID: verify who your players are.

## Updating and restarting plugins

`reload` in the console, `/beacon reload` in game (admins) and the control port's `/reload` reread
`beacon.toml` and then go through the plugins:

- A plugin with a staged `<executable>.new` next to its program (for example
  `plugins/delta/delta-beacon.new`) is updated: Beacon tells the plugin's own players
  "<plugin> is reloading: rejoin in a few seconds.", stops the plugin (`shutdown` with
  `"reason": "reload"`, then SIGTERM, then a kill after 10 seconds), renames the old program to
  `<executable>.bak_before_reload_<UTC time>`, moves the `.new` in (made executable) and starts it.
- If the new program fails to start or exits within 5 seconds, Beacon renames it to
  `<executable>.failed`, puts the old program back and starts that, and says so (ROLLED BACK).
- A plugin with no `.new` keeps running untouched, unless the command names it:
  `reload plugins` (`/beacon reload plugins`, `/reload?plugins=plugins`) restarts every plugin, and
  `reload <plugin>` (`/beacon reload delta`, `/reload?plugins=delta`) restarts that one.

Each plugin gets a line in the answer and in Beacon's log: kept, restarted, updated to which program
(md5 and, for a Go program, its commit), or rolled back. Only that plugin's players reconnect; the
relay's Bedrock players stay on.

## The protocol

For plugins in other languages, and for what the Go library does underneath. Beacon loads plugins
written for its own API version or an older one. It only adds within and between versions: a plugin
must ignore fields and notifications it does not know.

### Starting and stopping

Beacon runs the executable with the plugin's folder as its working directory and these
environment variables:

| Variable | |
|---|---|
| `BEACON_PLUGIN_ADDR` | `127.0.0.1:<port>`: connect here |
| `BEACON_PLUGIN_SECRET` | the secret for `hello`; a new one on every start |
| `BEACON_PLUGIN_NAME` | the plugin's name |
| `BEACON_PLUGIN_API` | the API version Beacon speaks (`3`) |
| `BEACON_PLUGIN_DATA` | a folder the plugin may write to (`<plugin folder>/data`) |

Beacon's own secrets (`BEACON_FORWARDING_SECRET`) are removed from the environment.

Everything the plugin writes to stdout and stderr goes into Beacon's log (stderr as warnings).

When the plugin exits, Beacon starts it again after 1 second, then 2, 4 and so on up to a minute.
The wait goes back to 1 second once a run has lasted longer than a minute.

When Beacon stops, it sends the `shutdown` notification and then SIGTERM (on Windows only the
notification), and kills the plugin if it has not exited 10 seconds later. On Linux the plugin is
also killed if Beacon dies without stopping it. A plugin should also stop when its connection to
Beacon closes.

### The connection

Connect to `BEACON_PLUGIN_ADDR` over TCP. Messages are
[JSON-RPC 2.0](https://www.jsonrpc.org/specification) objects, one per line: UTF-8 JSON followed by
`\n`, at most 4 MiB. Both sides send
requests and notifications (no `id`). Beacon's request ids are strings: send them back as they came.
Requests may be answered in another order than they were sent; those that only read or show something
run in order.

The first message must be the `hello` request. Beacon answers nothing else before it and closes a
connection that has not said hello within 10 seconds. A newer connection that says hello replaces
the older one.

### hello

```json
{"jsonrpc":"2.0","id":1,"method":"hello","params":{"secret":"<BEACON_PLUGIN_SECRET>","api_version":3,"version":"0.5.0"}}
```

Result:

```json
{
  "api_version": 3,
  "beacon_version": "6d1789a",
  "name": "delta",
  "config": {"listen": "0.0.0.0:25565"},
  "permissions": ["sign-logins", "players", "commands"],
  "backends": [ ...as in backends.list... ],
  "commands": [ ...as in commands.list for everyone (no xuid)... ]
}
```

`api_version` is the version both speak: the plugin's or Beacon's, whichever is older. A plugin that
also runs on an older Beacon checks it and the `permissions` it got. `commands` is `null` without the
`commands` permission.

`config` is the plugin's `[plugins.<name>]` table without Beacon's own keys. TOML numbers arrive as
JSON numbers.

### Events

`events.subscribe` replaces what this connection is subscribed to:

```json
{"events": [{"event": "chat", "priority": 10}, {"event": "packet", "packets": [9], "from": "server", "observe": true}]}
```

A higher `priority` is asked first. `observe`: only told, never waited for. `packets` and `from`
(`client`, `server`, or left out for both) are for `packet`.

Beacon then sends `event.<name>`: `join`, `leave`, `switch` and `config` as notifications, the rest as
requests to answer within the time in the [table](#events). Every field of an answer is optional; `{}`
changes nothing.

| Event | Params | Answer |
|---|---|---|
| `login_check` | `player`, `playfab_id`, `title_id`, `client_data`, `login` (base64), `world_join`, `join_host`, `nonce` (`ok`, `wrong` or empty), `datacenter` | `allow`, `message` |
| `login_refused` | `player`, `reason` | |
| `login` | `player` | `allow`, `message` |
| `choose_server` | `player`, `servers` (the order Beacon would try), `server` (an earlier plugin's choice) | `server` |
| `before_switch` | `player`, `server`, `reason` (why their server let them go, or empty) | `allow`, `message`, `server` |
| `kicked` | `player`, `server`, `reason`, `next` (the servers Beacon would try) | `server` or `disconnect` (the message) |
| `chat` | `player`, `message` | `allow`, `message` |
| `command` | `player`, `line` (with the slash) | `allow`, `line` |
| `packet` | `xuid`, `from`, `id`, `payload` (base64) | `drop`, `payload` |
| `server_list` | `name`, `level`, `players`, `max_players` | the same fields |
| `join`, `leave` | `player` | |
| `switch` | `player`, `from` | |
| `config` | `config` (all of the new settings) | |
| `reload` | | |

A `player`:

```json
{"xuid": "2535...", "name": "Steve", "uuid": "...", "server": "lobby", "address": "203.0.113.5:51000",
 "edition": "bedrock", "role": "admin", "world": "main", "join_address": "play.example.com:19132",
 "protocol": 2193, "version": "1.26.30", "language": "en_US", "device_os": 7, "device_model": "...",
 "ping": 42, "plugin": "delta", "split_screen": false, "since": "2026-01-01T12:00:00Z"}
```

Fields that are not known or empty are left out; `ping` is -1 when not known.

### Requests

Permission `proxy`. A result not named is `{}`.

| Method | Params | Result |
|---|---|---|
| `proxy.info` | | `version`, `players`, `first_server` |
| `proxy.players` | | `players` |
| `proxy.player` | `xuid` or `name` | `player` |
| `proxy.servers` | | `servers`: `name`, `address`, `transport`, `forwarding`, `java_native`, `players` |
| `proxy.server_up` | `server` | `up` |
| `proxy.message` | `xuid`, `message` or `lines` | |
| `proxy.broadcast` | `message` or `lines`, `server` (optional) | `players`: how many got it |
| `proxy.title` | `xuid`, `title`, `subtitle`, `action_bar`, `fade_in`, `stay`, `fade_out` (ticks) | |
| `proxy.toast` | `xuid`, `title`, `message` | |
| `proxy.kick` | `xuid`, `reason` | |
| `proxy.ban` | `xuid`, `name`, `reason`, `seconds` (0: for good), `by` | |
| `proxy.unban` | `xuid` | `was_banned` |
| `proxy.connect` | `xuid`, `server` | |
| `proxy.transfer` | `xuid`, `address` | |
| `proxy.packet` | `xuid`, `to` (`client` or `server`), `id`, `payload` (base64) | |
| `proxy.form` | `xuid`, `form` (the game's form JSON) | `answer` (the game's), or `closed: true` |
| `proxy.command` | `line` (a console command) | `lines` |
| `proxy.add_server` | `name`, `address`, `transport`, `forwarding` | |
| `proxy.remove_server` | `name` | |
| `proxy.register_command` | `name`, `description`, `aliases`, `role`, `overloads` | |
| `proxy.unregister_command` | `name` | |
| `proxy.register_route` | `path` | |

`overloads` is a list of forms, each a list of parameters: `{"name", "type", "options", "optional"}`.
When a player runs the command, Beacon asks `event.command_run` with `player`, `command`, `label`,
`args` and `raw`, and shows the `lines` of the answer.

For a request to the control port under a registered `path`, Beacon asks `event.http` with `method`,
`path`, `query`, `content_type` and `body` (base64), and answers with your `status`, `content_type` and
`body`.

### inspect.open

[Inspects players](#inspecting-players) (permission `inspect`). It is the first line on a new connection
to `BEACON_PLUGIN_ADDR`, in place of `hello`:

```json
{"jsonrpc":"2.0","id":1,"method":"inspect.open","params":{"secret":"<BEACON_PLUGIN_SECRET>",
 "client":[144,30],"server":[12,19],"ask":true}}
```

`client` and `server` are packet ids; with `ask` false the client's packets don't wait. After the answer
line both directions carry frames: the length of the rest (4 bytes), a type (1 byte), the rest. Numbers
are little-endian; a *string* is its length as a varuint and its bytes.

| From Beacon | After the player's number (4 bytes) |
|---|---|
| 1 start | JSON: the fields of `login_check`, `offer`, `runtime_id`, `unique_id`, `first_packet`, `cache_status`, `on_server`, `start_game`, `resumed`, `state` |
| 2 batch | the mark (8 bytes), the server (string), how many packets (varuint), each packet with its header (string) |
| 3 answered | the game's answer (8 bytes): the mark times 1,000,000, on PlayStation times 1,000 |
| 4 client packet | a question number (4 bytes, 0: don't answer), the packet id (4 bytes), the payload |
| 5 new server | its name (string), the StartGame payload |
| 6 bad packet | what was wrong with a packet Beacon dropped |
| 7 end | |

| To Beacon | Body |
|---|---|
| 1 answer | the question number (4 bytes), 1 to let the packet through or 0 to drop it |
| 2 ignore | the player's number (4 bytes): no more of this player |
| 3 ask | 1 or 0, as `ask` |

### player.open

Brings a player in (permission `sign-logins`). It is the first line on a new connection to
`BEACON_PLUGIN_ADDR`, in place of `hello`:

```json
{"jsonrpc":"2.0","id":1,"method":"player.open","params":{"secret":"<BEACON_PLUGIN_SECRET>",
 "name":"Steve","address":"203.0.113.5:51000","edition":"java","server":"","proxied":false,"connection":"17"}}
```

After the answer line, both directions carry Bedrock packet batches, each after its length as 4
bytes, big-endian (at most 16 MiB). A batch is not compressed or encrypted: each packet's length as a varuint32,
then the packet. The first packet is the player's Login (there is no RequestNetworkSettings), signed
with a key of the plugin's.

`server` is the server they asked for, or empty. `proxied`: a Java proxy in front does `/server`,
`/send`, `/glist`, bans and mutes. With a `connection`, a name of the plugin's own, Beacon asks
`player.transfer` (`{"connection", "address"}`) on the main connection when the player should go to a
server that speaks their own game.

The connection stays on this machine, so Beacon can't measure the player's ping on it. With a
`connection`, tell it with a notification, every few seconds or when it changes:

```json
{"jsonrpc":"2.0","method":"player.ping","params":{"connection":"17","ms":42}}
```

`ms` is the round trip between the player and the plugin. Without it `/ping <player>` says "not
measured yet".

### log

A notification (or request) that writes a line to Beacon's log:

```json
{"jsonrpc":"2.0","method":"log","params":{"level":"info","msg":"Java listener started","attrs":{"addr":"0.0.0.0:25565"}}}
```

`level` is `debug`, `info`, `warn` or `error`. Debug lines show when Beacon runs with `-debug`.

### Notifications from Beacon

| Method | Params | |
|---|---|---|
| `backends.changed` | `{"backends": [...]}` | the servers changed |
| `shutdown` | `{"reason": "stop"}` or `{"reason": "reload"}` | exit within 10 seconds |
| `player.kick`, `player.message`, `player.move` | [below](#bridges-that-log-in-to-the-servers-themselves) | with the permission `players` |

### backends.list

The servers in `beacon.toml`:

```json
{"backends": [
  {"name": "lobby", "address": "http://127.0.0.1:19133", "transport": "nethernet", "forwarding": "endstone", "java_native": false},
  {"name": "javaworld", "address": "127.0.0.1:19140", "transport": "raknet", "forwarding": "beacon", "java_native": true}
]}
```

- `transport`: `nethernet` (`address` is the server's NetherNet signaling URL), `raknet` or `tcp`
  (`address` is host:port).
- `forwarding`: how logins to the server are signed: `endstone` (Endstone's `[proxies.endgate]`)
  or `beacon` (Beacon's claim, [forwarding.md](forwarding.md)).
- `java_native`: `java-native = true` in `beacon.toml`.
- `java_address` (version 2, only when set): `java-address` in `beacon.toml`, where Java players
  reach a `java_native` server.

When `beacon.toml` is reloaded, Beacon sends the new list as the `backends.changed` notification:
`{"backends": [...]}`.

### Bridges that log in to the servers themselves

Versions 1 and 2 were made for this: the plugin dials your servers itself, Beacon signs the logins,
and the plugin tells Beacon who is on. It still works. A new plugin is better off with
[player.open](#playeropen), where Beacon does all of it.

#### login.sign

Needs the `sign-logins` permission. The plugin makes its own Bedrock login with its own key for
each connection, as a client does. Beacon signs it for one server with that server's forwarding,
so the forwarding keys and the forwarding secret never leave Beacon.

```json
{"jsonrpc":"2.0","id":2,"method":"login.sign","params":{
  "backend": "lobby",
  "player": {"xuid": "2535...", "name": "Steve", "identity": "<uuid>", "address": "203.0.113.5:51000"},
  "identity_public_key": "<base64 DER public key of the plugin's key for this connection>",
  "claims": {"xid": "2535...", "xname": "Steve", "cpk": "<the same public key>", "...": "..."}
}}
```

The result depends on the server's `forwarding`:

- `endstone`:

  ```json
  {"forwarding": "endstone", "token": "<JWT>"}
  ```

  `token` is `claims` with `iat`, `exp` and `endgate:player_info` (the player's IP from
  `player.address`) added, signed ES384 with Beacon's forwarding key, whose public key is the `kid`.
  The plugin uses it as the login's token (`AuthenticationType` 0). `claims` must hold `xid` and
  `cpk`; `cpk` stays the plugin's key, which signs the client data and does the encryption handshake
  and, over NetherNet, the connection's identity.

- `beacon`:

  ```json
  {"forwarding": "beacon", "field": "BeaconForwarding", "claim": {"v":1, "xuid":"2535...", "...":"..."}}
  ```

  The plugin puts `claim` in the login's client data under `field` and signs the client data with
  its key. The claim is bound to `identity_public_key` ([forwarding.md](forwarding.md)), so it is
  only good for logins made with that key. This needs `mode = "relay"`.

Beacon logs each login it signs (`plugins: login signed`, with the plugin, server, XUID and name).

Before signing, Beacon checks the player as it checks a Bedrock player joining through it: bans (by
XUID and by the address in `player.address`), a closed network (`/beacon close`: only staff), the
global `allowed-xuids`, and the server's own `allowed` list. A refused login is answered with error
**-32005**, whose `message` is what the player should read (for a ban: the reason and the time
left). Every move to another server is a new login, so it is checked again.

#### Players (permission `players`)

A plugin that brings players onto the network itself (Delta's Java players never pass through
Beacon: Delta dials the servers) reports them, so Beacon knows them. Players are keyed by `xuid`,
the XUID the plugin logs them in with. When the plugin's connection ends, Beacon forgets its
players.

##### players.join

```json
{"method":"players.join","params":{"xuid":"2535...","name":"Steve","uuid":"<the player's own account UUID>","server":"lobby","address":"203.0.113.5:51000"}}
```

Send it once the player is on their first server. Beacon checks the player as at `login.sign` and
answers -32005 (the message to show) if it refuses them; the plugin then disconnects them. A
player another plugin reported is refused with -32003. Result: `{}`.

Joined players are in `/glist` (under their server, counted as Java) and `/ping`'s suggestions, and staff reach them with `/kick`, `/ban`, `/banip`, `/mute`
and `/send` from Bedrock, the console, the Java proxy and other plugin players.

##### players.switch

`{"xuid": "2535...", "server": "pvp"}`: the player is on another server now (after a
`player.move`, or a move of the plugin's own).

##### players.leave

`{"xuid": "2535..."}`: the player left.

##### chat.check

Before a player's chat line goes to their server:

```json
{"method":"chat.check","params":{"xuid":"2535...","message":"hello"}}
```

```json
{"allow": false, "lines": ["§cYou are muted (59m)."]}
```

`allow` false: do not send the line; show `lines` (Bedrock formatting, `§` codes) to the player.
`{"allow": true}` otherwise. Cross-server chat needs nothing more: the player is on their server
as any player is, and the server shares its chat as it does for everyone.

##### Notifications from Beacon to the plugin

Only for players the plugin reported, and only with the `players` permission:

| Method | Params | What the plugin does |
|---|---|---|
| `player.kick` | `{"xuid": "...", "reason": "You were kicked: spam."}` | disconnects the player with `reason` (a `/kick`, a `/ban`, closing the network) |
| `player.message` | `{"xuid": "...", "lines": ["§a..."]}` | shows the lines (`§` codes): a `/mute` notice and staff command notes for staff |
| `player.move` | `{"xuid": "...", "server": "pvp"}` | moves the player to that server (`/server`, `/send`), then sends `players.switch`. For a `java_native` server with a `java_address`, a Java plugin sends a Java transfer there instead |

#### Commands (permission `commands`)

Beacon's own commands work for a plugin's players as for Bedrock players: the plugin intercepts
the ones Beacon owns and has Beacon run them as that player. Beacon checks permissions the same
way: admins and moderators by XUID in `beacon.toml`, and the moderators' limits (no acting on
staff, bans and mutes up to a day, lifting only their own). A command the player may not use is
answered `handled: false`, so the plugin sends it on to the server like any other, as Beacon does
for a Bedrock player.

##### commands.list

`{"xuid": "2535..."}` (or `{}` for the commands everyone has):

```json
{"commands": [
  {"name": "server", "description": "Move to another server of this network", "usage": "/server [name]"},
  {"name": "ban", "description": "Ban a player", "usage": "/ban <player> [time] [reason]"},
  {"name": "msg", "check": true}
]}
```

The list depends on the player: everyone has `server`; moderators add `glist`, `kick`, `ban`,
`unban`, `mute`, `unmute`, `banlist`, `mutelist`; admins also `banip`, `unbanip`, `send`, `beacon`,
and `broadcast` where Beacon has it. Ask again when a player joins (staff
lists change with `beacon.toml`).

`check: true` marks commands Beacon only checks: `msg`, `tell`, `w`, `whisper`, `r`, `reply`, `me`,
`say` are refused while the player is muted, and otherwise go to the server (`handled: false`).
Run them through `commands.run` too, but leave their tab completion to the server.

##### commands.run

```json
{"method":"commands.run","params":{"xuid":"2535...","line":"/server pvp"}}
```

```json
{"handled": true, "lines": ["§eYou are on lobby. Servers: ..."]}
```

`line` with or without the `/`. `handled` false: Beacon did not answer it; send the line to the
player's server as typed. `lines` are what Beacon says to the player (`§` codes). A command can also
make Beacon send notifications: `/server pvp` sends `player.move` for this player, `/kick` a
`player.kick` for another. Staff commands are logged and shown to the other staff, as for Bedrock
staff.

##### commands.complete

```json
{"method":"commands.complete","params":{"xuid":"2535...","line":"/server p"}}
```

```json
{"suggestions": ["pvp"]}
```

Suggestions for the last word of `line` (after a trailing space: the next argument), for one of
the player's `commands.list` commands: server names, online players of both editions, times, and
subcommands.

### Errors

JSON-RPC's own codes (-32700 parse error, -32601 no such method, -32602 bad params, -32603 internal
error) and these:

| Code | |
|---|---|
| -32001 | permission denied |
| -32002 | not provided by this Beacon |
| -32003 | the request failed (the message says why, e.g. an unknown server) |
| -32004 | wrong secret, or no `hello` yet |
| -32005 | Beacon refuses the player (`login.sign`, `players.join`): the message is what they read |
| -32006 | that player is not online |
