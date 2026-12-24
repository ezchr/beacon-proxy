# Beacon Proxy

*Formerly **nether2rak**. If you used nether2rak, see [Migrating from nether2rak](docs/migrating.md).*

Beacon is a proxy for Minecraft: Bedrock Edition. Put it in front of your servers and it:

- **moves players between servers** with `/server`, without them leaving the game (like Velocity
  does for Java Edition);
- **lists your server on the Friends tab**, so players join from their friends list on any device,
  consoles included;
- **lets players join by IP** from the server list.

It works with Bedrock servers that speak NetherNet: Bedrock Dedicated Server (BDS), Dragonfly,
Geyser and others. It can run on the same machine as your servers or on its own.

## Quick start

1. Download `beacon` for your system from the [latest release](../../releases/latest) and put it in
   an empty folder.
2. Run it once: `./beacon` (Windows: `beacon.exe`). It writes `beacon.toml` and
   `forwarding.secret`, says what to do next, and stops.
3. Open `beacon.toml` and list your servers:

   ```toml
   [servers]
   lobby = "127.0.0.1:19133"
   survival = "127.0.0.1:19134"
   try = ["lobby"]
   ```

4. Set up each server for Beacon (next section).
5. Start Beacon again. It asks you to sign in with a Microsoft account: open the link it prints
   and enter the code. **Don't use your main Xbox account:** make a separate one for Beacon. The
   world is shown as hosted by it, and everyone who wants to see it on the Friends tab has to be its
   friend.

Players now find the world on the Friends tab once they friend the Beacon account, or join by your
IP and port 19132.

## Setting up your servers

In relay mode (the default) Beacon logs into your servers for the players, so each server must
accept Beacon's login: turn its own Xbox check off. Beacon has already checked the player.

| Server | Setting |
|---|---|
| BDS | `online-mode=false` in `server.properties` (`true` with `forwarding = "endstone"`), and see [Forwarding](#forwarding-who-the-player-is) for players' XUIDs. Next to other kinds of servers, also `block-network-ids-are-hashes=false`: players can't move between servers that number blocks differently. |
| Dragonfly | `AuthEnabled = false` under `[Server]` |
| Geyser | `validate-bedrock-login: false` (under `advanced:`, `bedrock:`); Floodgate features then stop working |

With its Xbox check off, a server lets in anyone who reaches it, so only Beacon may reach it.

### Example: Beacon on the same machine

```toml
[servers]
lobby = "127.0.0.1:19133"
survival = "127.0.0.1:19134"
try = ["lobby"]
```

Keep the servers' ports closed to the internet (bind them to `127.0.0.1`, or firewall the ports).
Players only ever connect to Beacon.

### Example: Beacon on another machine

Beacon on `203.0.113.5`, a server on `198.51.100.7`:

```toml
[servers]
lobby = "198.51.100.7:19133"
try = ["lobby"]
```

On the server's machine, let only Beacon in. NetherNet carries the game over UDP on changing ports,
so allow everything from Beacon's IP rather than one port, and nothing else to the server:

```
ufw allow from 203.0.113.5
```

If you can add code to the server, also have it check Beacon's signature on each login (see
[forwarding](docs/forwarding.md)); then even a connection that gets past the firewall is refused.

### Server options

A server is either just its address, or a table with more options:

```toml
[servers]
lobby = "127.0.0.1:19133"
survival = { address = "127.0.0.1:19134", forwarding = "endstone" }
```

| Option | Meaning |
|---|---|
| `address` | where Beacon reaches the server (`host:port`); the only one you must give |
| `forwarding` | how the server learns who the player is: leave it out for Beacon's signature, or `"endstone"`. See [Forwarding](#forwarding-who-the-player-is). |
| `resource-packs` | `false` leaves the server's resource packs out of what players get, `"on-join"` gives them only to players going to that server ([below](#leaving-out-a-servers-resource-packs)) |
| `transport` | `"nethernet"` (default), `"raknet"` for a server that only speaks RakNet, or `"tcp"` for a server on the same machine that listens on TCP ([below](#tcp-for-servers-on-the-same-machine)) |
| `encryption`, `compression` | `false` asks a `"tcp"` server not to encrypt or compress the link ([below](#tcp-for-servers-on-the-same-machine)) |
| `protocols` | the game versions (protocol numbers) the server takes, e.g. `[2193]`; leave it out for every version Beacon serves |
| `native` | newer versions the server speaks itself; players on the other versions it takes are translated by Beacon |
| `hold` | how long to keep the server's players on Beacon while it restarts, `"60s"` by default ([below](#holding-players-while-a-server-restarts)); `false` moves them to another server at once |
| `client-side-generation` | `true` lets players who join to go to this BDS server build its far chunks themselves (`client-side-chunk-generation-enabled`); left out, Beacon tells it no player can, and it sends every chunk, so players moving there from another server see its world |
| `allowed` | the only players (XUIDs) who may join the server, e.g. `["2535400000000000"]`; others are told it is closed and do not see it in `/server`. Leave it out for everyone. |
| `hold-message`, `hold-reasons` | the title held players see, and more kick messages that mean the server is restarting ([below](#holding-players-while-a-server-restarts)) |

### TCP for servers on the same machine

A server on the same machine as Beacon can be reached over TCP instead of RakNet. RakNet spends work
on acknowledgements, resends and splitting packets that a local TCP link does not need, so Beacon
uses less CPU (about 10-13% in our tests). Encrypting and compressing a link that never leaves the
machine only costs CPU on both ends too, so you can turn both off:

```toml
[servers]
lobby = { address = "127.0.0.1:19133", transport = "tcp", encryption = false, compression = false }
```

The server must listen on TCP: Dragonfly with gophertunnel's TCP network (`Network.Transport`
including `"tcp"`), on an address only Beacon can reach, such as `127.0.0.1`. `encryption` and
`compression` only work with `transport = "tcp"`. Players' own connections to Beacon are always
encrypted.

### Holding players while a server restarts

When a server goes down, its players stay on Beacon for up to 60 seconds, in the world they were
in, frozen in place with a title saying the server is restarting. They are put back on the same
server as soon as it is up again: no loading screen and no trip through another server. `hold`
changes the time for a server, and `hold = false` moves its players to another server at once.

```toml
[servers]
kits = { address = "127.0.0.1:19135", transport = "tcp", hold = "90s" }
```

- A server that is not back within the hold time (at most `"10m"`) sends its players on as before.
- Only a server going down holds its players: the connection closing or breaking, or a kick
  message that says so ("restart", "server closed", "shutting down", Dragonfly's default). A server
  kicking or banning one player shows them the kick as before. If your server says something else
  when it stops, add it with `hold-reasons = ["see you soon"]` (parts of the message, any case).
- `hold-message = "Back in a moment..."` changes the title (default "Server restarting, hold on...").
- Held players still count as on that server (`/glist`, the Friends tab), and can use `/server` to
  go elsewhere while they wait.
- Players come back four at a time, so a full server does not log in all at once.
- If the server comes back with the player in another dimension than before, they are moved there
  with a normal dimension change.

### Leaving out a server's resource packs

Players get every server's resource packs when they join. To leave one server's packs out (say an
older copy of a server whose blocks the other servers' packs already draw), write it as a table:

```toml
[servers]
lobby = "127.0.0.1:19133"
old = { address = "127.0.0.1:19134", resource-packs = false }
```

Its blocks and items still work; they are drawn by the other servers' packs.

To give a server's packs only to the players who go there, use `resource-packs = "on-join"`:

```toml
creative = { address = "127.0.0.1:19135", resource-packs = "on-join" }
```

Players joining the network do not download them. A player who moves to that server (`/server`,
`/send`, a menu) joins again to download its packs: Beacon transfers them to `rejoin-address`
(`[advanced]`, your network's own address; without one they are asked to join again) and puts them
on the server once they are back. Players joining straight to it (its address as a forced
host, or it first in `try`) get its packs at once.

This happens every time a player goes there from another server, also when they have downloaded the
packs before: only at a join does the client say which packs it is missing, so a player who deleted
them gets them again. A client that still has them downloads nothing.

### Keeping players' own packs

A server that requires its resource packs also turns off the packs players picked themselves (their
global resource packs) while they play there. To keep those on, underneath the server's packs, set
`keep-player-packs = true` on the server:

```toml
[servers]
lobby = { address = "127.0.0.1:19133", keep-player-packs = true }
creative = { address = "127.0.0.1:19135", resource-packs = "on-join", keep-player-packs = true }
```

Players still have to download the server's packs if the server requires them; only whether their own
packs stay on changes. Beacon applies it where the server's packs go: a server whose packs every player
downloads on joining the network sets it for every join (if any such server requires its packs and
does not keep player packs, they are off everywhere); an `"on-join"` server sets it for the joins that
go to it. A client takes it at its join, so after a change players get it the next time they join.

### When a server changes its packs

Beacon checks every server's packs when it comes back up and every 10 minutes. A player whose client
has an older copy of a server's pack joins again (to `rejoin-address`) the next time they go to that
server, to download the new one; players on other servers are not disturbed. The new list only counts
once Beacon has downloaded the packs and read the server's new content, so no join gets half of it.

A client never downloads the same pack uuid and version twice. If a server changes a pack without
raising its version, Beacon serves the new content under a version of its own (written into the pack's
manifest; the first content keeps the server's version, `network/packs/first.json`) and logs a warning,
so players download it instead of keeping the old copy. Raising the version yourself is still better.

### Forwarding: who the player is

Your server only sees Beacon's login, so Beacon also tells it who the player really is. How depends
on the server, set per server with `forwarding`:

| Your server | `forwarding` | Also do | Players' real XUID |
|---|---|---|---|
| Dragonfly, Geyser | leave it out | nothing (Dragonfly can also [check Beacon's signature](docs/forwarding.md)) | yes |
| BDS with Endstone 0.12 or newer | `"endstone"` | [install Beacon's key](#endstone-012-and-newer) | yes |
| BDS with an older Endstone | leave it out | install [xuidforward](#older-endstone-xuidforward) | yes |
| BDS without Endstone | leave it out | nothing possible | no ([why](#bds-without-endstone)) |

#### Leaving it out: Beacon's signature

Beacon signs every login with the secret in `forwarding.secret`. A server that checks it (Dragonfly
with Beacon's Go package, xuidforward) refuses any login that didn't come through Beacon; one that
doesn't simply ignores it. Details and the format: [forwarding](docs/forwarding.md).

#### Endstone 0.12 and newer

Endstone 0.12 can trust a proxy's own key beside Microsoft's (`[proxies.endgate]` in
`endstone.toml`), so the server checks each login like any online one and keeps everything that
goes by XUID: ops, permissions, the allowlist and plugins. No plugin needed.

1. Set the server to `forwarding = "endstone"` in `beacon.toml` and start Beacon. It makes
   `endstone-forwarding.pem` in its folder.
2. Copy that file to the server as `keys/forwarding_key.pem`.
3. In the server's `server.properties`, set `online-mode=true`.
4. In the server's `endstone.toml`:

   ```toml
   [proxies.endgate]
   enabled = true
   forwarding-key-file = "keys/forwarding_key.pem"
   ```

The server now refuses any login that didn't come through Beacon (the message names endgate, the
proxy Endstone wrote this for; Beacon uses the same format) and sees players' own IP addresses.
Keep `endstone-forwarding.key`, next to Beacon, private: it is what signs the logins.

#### Older Endstone: xuidforward

Install [xuidforward](https://github.com/ezchr/xuidforward), an Endstone plugin by Beacon's author,
version 1.0.5 or newer, and give it the same `forwarding.secret` (its README shows how). Keep
`online-mode=false`.

#### BDS without Endstone

Plain BDS throws away the XUID of a login it didn't get from Microsoft. Beacon gives each player the
same stand-in ID every time, so their saves stay, but anything that goes by XUID (ops and
permissions by XUID, the allowlist) doesn't work, and a player who once joined the server directly
has separate saves there. If you need XUIDs without Endstone and don't need `/server` switching, use
[relayless mode](#without-server-switching-relayless-mode): players log in to BDS themselves.

## Without server switching (relayless mode)

If you don't need `/server` switching between servers, set (see
[Relay and relayless mode](docs/modes.md)):

```toml
mode = "relayless"
```

Beacon then lists your server on the Friends tab as usual, but hands each player straight to it
instead of carrying their connection, so it is not in the connection at all: players keep playing
through a Beacon restart, and Beacon's machine carries no game traffic. Your server keeps its own
Xbox check on (`online-mode=true`), needs nothing else, and must be reachable by players. It must
offer NetherNet (BDS 1.26.60+ does by default).

## What else it does

All on by default unless noted; details in [Features](docs/features.md).

- **Different content per server:** servers may have their own resource packs, blocks and items;
  Beacon merges and renumbers them, so players move between a vanilla server and a modded one.
- **Private command blocks:** players can't read the commands in command blocks and NPCs.
- **Datacenter block (opt-in):** turns away joins from hosting providers' IP ranges you list.
- **Bans and mutes:** `/ban`, `/banip` and `/mute` across all your servers, for offline players
  too, with an optional time.
- **Packet logs:** `debug Steve` writes what a player sends and gets to a file, for when something
  goes wrong in game. See [Debugging](docs/debugging.md).
- **Skins for Java players:** uploads Bedrock skins to GeyserMC's skin API, for servers with Java
  players.
- **HTTPS certificates (opt-in)** for joining by address: a free one from Let's Encrypt (`domain`)
  or your own (`tls-cert`, `tls-key`).
- **Plugins:** commands, events, menus, servers that come and go, or players from another game, in
  programs of your own that run beside Beacon. See [Plugins](docs/PLUGINS.md).
- **Split-screen:** a console player's split-screen guests join as players of their own and follow
  their host between servers.
- **Network-wide player count** in the server list.
- **Cross-server chat (opt-in):** your servers can share chat through the [control API](docs/control-api.md).

## The config file

Beacon writes `beacon.toml` on first start. The settings most networks change are set in it; every
other one is there as a comment with its default, one line each. The full list, with values and
defaults: [beacon.toml reference](docs/config.md).

**Why Beacon needs an Xbox account:** Beacon asks you to sign in on start and keeps the sign-in in
`token.json`. It needs it for two things:

- **The Friends tab:** a world on the Friends tab is always hosted by an Xbox account; players see it
  once they are friends with that account. A world holds 30 players at once on Xbox's side; Beacon
  opens another one for the same account when it fills up, so more can join. See
  [Friends tab](docs/friends-tab.md).
- **Connecting to your servers:** Beacon connects to your servers for its players, and NetherNet
  servers (BDS 1.26.60+, Dragonfly, Geyser) refuse a connection that doesn't carry an identity from
  an Xbox account, even with `online-mode=false`. Your servers need no account themselves.

## Commands

These are for relay mode only: in [relayless mode](#without-server-switching-relayless-mode)
Beacon only puts your server on the Friends tab and has no in-game commands.

In game, for everyone: `/server [name]` and `/ping [player]` (your ping, or another player's; `@a`,
`@r`, `@s` and `@p` work too). Only the player who types `/ping` sees the answer.
In game, for Beacon's admins: `/glist`, `/send <player|all|current> <server>`, `/kick <player> [reason]`,
`/broadcast [on|off] [world]`, `/beacon reload`, and [bans and mutes](docs/features.md#bans-and-mutes):

```
/ban Steve 7d griefing
/banip Steve 30d
/mute Steve 1h spam
/unban Steve
```

Admins are the `admins` in `beacon.toml`, and anyone you add with `admin add <player>` in the console.

In Beacon's console:

| Command | |
|---|---|
| `end` | stop Beacon |
| `glist` | who is on which server |
| `send <player\|all> <server>` | move players |
| `broadcast [on\|off] [world]` | show or hide worlds on the Friends tab: every world, or one by name; alone, lists them |
| `invites start\|stop\|status` | Xbox invites to the players `beacon scrape` found |
| `friendadd <server>\|stop\|status` | friend requests to the players seen on a server |
| `reload [plugins\|<plugin>]` | reread `beacon.toml` without a restart, and say what still needs one; update or restart plugins |
| `ban`, `banip`, `mute`, `unban`, `unbanip`, `unmute`, `banlist`, `mutelist` | as in game, without the slash |
| `admin add\|remove <player>`, `admin list` | make or unmake a Beacon admin |
| `debug` | log packets to a file; type it alone for how, or see [Debugging](docs/debugging.md) |
| `help` | list the commands |

Running as a service, with no console? `ban`, `admin` and `debug` work through the
[control API](docs/control-api.md) too.

From a shell:

| Command | |
|---|---|
| `beacon accounts list` | the Xbox accounts hosting the world, with their friend counts |
| `beacon accounts add <name>` | add another hosting account (30 more join slots) |
| `beacon accounts remove <name>` | remove one |
| `beacon -offline` | run only `beacon.toml` and the plugins, without signing in: for trying plugins against test servers, see [plugins](docs/PLUGINS.md) |
| `beacon scrape <server>` | collect the players seen on a server or friends' worlds, to invite them; see [scraper](docs/scraper.md) |
| `beacon worlds` | the Friends-tab worlds the scraper account's friends have open |

## Running it as a service (Linux)

```ini
# /etc/systemd/system/beacon.service
[Unit]
Description=Beacon Proxy
After=network-online.target

[Service]
WorkingDirectory=/opt/beacon
ExecStart=/opt/beacon/beacon
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

Sign in once by running `./beacon` by hand in that folder, then
`systemctl enable --now beacon`.

## More

- [beacon.toml reference](docs/config.md): every setting, its values and default.
- [Relay and relayless mode](docs/modes.md): what each does and when to pick it.
- [Features](docs/features.md): everything else Beacon does, and how to set it up.
- [Debugging](docs/debugging.md): see the packets between a player and your servers.
- [Player-info forwarding](docs/forwarding.md): how servers know a login came from Beacon, and
  the claim format for writing a check for another server.
- [Friends tab](docs/friends-tab.md): accounts, friend limits and invites.
- [Plugins](docs/PLUGINS.md): installing plugins, and the plugin API for writing them.
- [Control API](docs/control-api.md): the local HTTP routes for your servers and scripts.
- [Scraper](docs/scraper.md): `beacon scrape`, which collects players to invite.
- [Building from source](docs/building.md)

## Credits

- [NetherConnect](https://github.com/GameParrot/netherconnect): the NetherNet-to-RakNet relay.
- [MCXboxBroadcast](https://github.com/MCXboxBroadcast/Broadcaster): broadcasting a world to the
  Friends tab.

Beacon's configuration, commands and player-info forwarding are modelled on
[Velocity](https://github.com/PaperMC/Velocity).

## License

MIT, see [LICENSE](LICENSE).
