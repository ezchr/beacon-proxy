# Plugins

A plugin is a program of its own that Beacon starts from the `plugins` folder. It can add commands, menus,
servers and rules for every server at once. Plugins need `mode = "relay"`.

## Installing one

Put its folder in `plugins/` and restart Beacon, or type `reload`:

```
plugins/hub/plugin.toml
plugins/hub/hub            the program (hub.exe on Windows)
```

Its settings go in `beacon.toml`, under `[plugins.hub]`; `enabled = false` turns it off. `reload hub`
restarts it. To update one, put the new program beside the old one as `hub.new` and type `reload`: if it
doesn't start, the old one comes back.

A plugin runs with all of Beacon's rights on the machine. Only install ones you trust.

## Writing one

```
mkdir hub && cd hub
go mod init hub
go get github.com/ezchr/beacon-proxy/plugin@latest
```

`main.go`:

```go
package main

import "github.com/ezchr/beacon-proxy/plugin"

type settings struct {
	Greeting string `json:"greeting"` // the names in beacon.toml, as json tags
}

func main() {
	plugin.Main(func(b *plugin.Beacon) error {
		s := settings{Greeting: "Welcome"}
		if err := b.Config(&s); err != nil {
			return err
		}
		b.OnJoin(func(p *plugin.Player) { p.Message("§a" + s.Greeting + ", " + p.Name) })
		return b.Command(plugin.Command{Name: "hub", Description: "Back to the lobby",
			Run: func(c *plugin.Call) {
				if err := c.Player.Connect("lobby"); err != nil {
					c.Reply("§c" + err.Error())
				}
			}})
	})
}
```

`plugin.toml`:

```toml
name = "hub"
version = "1.0.0"
api-version = 3
executable = "hub"
permissions = ["proxy"]
```

Put both in your Beacon's `plugins/hub` folder and type `reload`:

```
go build -o /path/to/beacon/plugins/hub/ .
cp plugin.toml /path/to/beacon/plugins/hub/
```

[`plugin/example`](../plugin/example) is a bigger one. Every function is described in the
[`plugin` package](../plugin) (`go doc -all github.com/ezchr/beacon-proxy/plugin`).

### Trying it without the game

`beacon -offline` runs only the plugins and signs in to nothing (in a new folder, start `beacon` once first:
it writes `beacon.toml`). In its console:

```
test servers               two empty servers, test1 and test2
test join Steve test1      a player joins; what they see is printed
test Steve /hub            they run a command; without the slash they chat
test Steve pick 0          they press the first button of a menu
```

## What there is

| | |
|---|---|
| **Events** | `OnLogin`, `OnChooseServer`, `OnJoin`, `OnBeforeSwitch`, `OnSwitch`, `OnKicked`, `OnChat`, `OnCommand`, `OnServerList`, `OnLeave`, `OnConfig`, `OnReload`, `OnServers` |
| **Players** | `b.Players()`, `b.Player("Steve")`; `Message`, `ShowTitle`, `ActionBar`, `Toast`, `Connect`, `Transfer`, `Kick`, `Ban` |
| **Menus** | `ShowMenu`, `Ask`, `ShowForm`: they return when the player has answered, so use a goroutine in a command |
| **Servers** | `b.Servers()`, `ServerUp`, `AddServer`, `RemoveServer` |
| **Commands** | `b.Command`: arguments the game completes, aliases, `Role` or `Permission`. It replaces Beacon's or a server's command of that name |
| **Permissions** | `p.HasPermission("queue.skip")`: from `[permissions]` in `beacon.toml`, or set by a plugin with `p.SetPermission` |
| **Timers** | `b.After`, `b.Every` |
| **Your servers** | `b.OnMessage("beacon:queue", ...)`, `p.SendMessage`, `b.SendToServer`, see below |
| **Other plugins** | `b.Serve("join", ...)` in one, `b.Call(ctx, "queue", "join", ...)` in the other; `depends = ["queue"]` in `plugin.toml` starts that one first |
| **Packets** | `OnPackets`, `WatchPackets`, `SendPacket` |
| **Console, HTTP** | `b.Console("reload")`; `b.Handle` answers on the control port |
| **Anticheats** | `OnLoginCheck`, `Inspect` (permission `inspect`) |
| **Other games** | `OpenPlayer` lets in players that don't play Bedrock, as [Delta](https://github.com/ezchr/delta) does for Java (permission `sign-logins`) |
| **Other game versions** | `TakeOtherVersions`, see below (permission `sign-logins`) |

Events that decide something wait for you, a few seconds at most; then Beacon goes on without the plugin.
With several plugins, the one with the higher `b.SetPriority` is asked first.

### Coming from Velocity or WaterdogPE

| There | Here |
|---|---|
| `LoginEvent`, `PostLoginEvent` | `OnLogin`, `OnJoin` |
| `PlayerChooseInitialServerEvent` | `OnChooseServer` |
| `ServerPreConnectEvent`, `ServerConnectedEvent` | `OnBeforeSwitch`, `OnSwitch` |
| `KickedFromServerEvent`, a reconnect handler | `OnKicked` |
| `ProxyPingEvent`, `ProxyQueryEvent` | `OnServerList` |
| `createConnectionRequest`, `connect` | `p.Connect` |
| `PluginMessageEvent`, `sendPluginMessage` | `OnMessage`, `SendMessage`, `SendToServer` |
| `hasPermission`, `PermissionsSetupEvent` | `HasPermission`, `SetPermission` in `OnLogin` |
| the scheduler | `After`, `Every` |
| `@Subscribe(order)` | `SetPriority`, for the whole plugin |
| forced hosts, fallback servers | `[forced-hosts]` and `try` in `beacon.toml` |

### Messages between a plugin and your servers

They travel on a player's connection as the game's `ScriptMessage` packet, so the server needs a plugin that
can send and read packets. The packet's identifier is the channel and must start with `beacon:`. Beacon
takes these out on both sides: a player never sees one and can't fake one. With nobody on a server, it can't
be reached this way; its machine can use the control port instead (`b.Handle`).

### Players on other game versions

Beacon tells a player of a version it doesn't speak that their game is outdated. A plugin can take them
instead ([beacon-multiversion](https://github.com/ezchr/beacon-multiversion) is a ready one):
`b.TakeOtherVersions()` returns a listener that gophertunnel can use as it is. Listen on it with
the old versions in `ListenConfig.AcceptedProtocols` (for example from
[go-multiversion](https://github.com/shawtymarco/go-multiversion)), and bring each player back in with
`OpenPlayer`, with their `RemoteAddr` as `From` and their client data passed on. Beacon then checks them
like any Bedrock player (datacenter block, per-address limits, Friends join check, bot logins, bans).

**Leave Xbox Live authentication on:** Beacon has not checked these players' sign-in, your listener does.

For old games to try joining from the Friends tab, set `protocol = 0` under `[advanced]` in `beacon.toml`.

Older games, such as 1.26.20, join by address over RakNet instead. While a plugin takes other versions,
Beacon answers RakNet on UDP at the `bind` port, so open that port. It can be the same one as
`nethernet-udp-port`.

## Other languages

Use `command = ["python3", "main.py"]` in place of `executable`. The program connects to
`BEACON_PLUGIN_ADDR` over TCP and speaks JSON-RPC 2.0, one JSON object per line. The first one is:

```json
{"jsonrpc":"2.0","id":1,"method":"hello","params":{"secret":"<BEACON_PLUGIN_SECRET>","api_version":3}}
```

The answer has its `config` and `permissions`. After that:

- **Events:** ask for them with `events.subscribe`, `{"events": [{"event": "chat"}]}`. Beacon sends
  `event.chat`; one with an `id` waits for an answer, such as `{"allow": false}` or `{}`.
- **Requests:** `proxy.players`, `proxy.message` `{"xuid", "lines"}`, `proxy.connect` `{"xuid", "server"}`
  and so on.
- **Commands:** `proxy.register_command`; Beacon asks `event.command_run`, answered with `{"lines": [...]}`.
- **Other versions:** `versions.take`; for each `player.incoming` `{"connection", "protocol", "address", "key", "raknet"}`
  (bring them back with `player.open` and `"incoming"`: that `connection`) open a new connection whose first line is `versions.accept` `{"secret", "connection"}`. It then carries the
  game's batches both ways, each after its length as 4 bytes, big-endian. With `raknet` true the batches
  start with `0xfe` and the login must turn on the game's encryption; otherwise they have no header and no
  encryption.
- **The end:** stop on the `shutdown` notification or when the connection closes.

The Go library is the reference: each function in [players.go](../plugin/players.go),
[network.go](../plugin/network.go), [commands.go](../plugin/commands.go) and [events.go](../plugin/events.go)
is one such message, with its fields as they are sent. Ignore fields and messages you don't know.
