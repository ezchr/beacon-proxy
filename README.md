# Beacon Proxy

A proxy for Minecraft: Bedrock Edition, like Velocity is for Java. It sits in front of your servers and

- **moves players between them** with `/server`, without leaving the game;
- **shows your network on the Friends tab**, so console players can join too;
- **lets players join by IP**.

It works with Bedrock Dedicated Server (BDS), Endstone, Dragonfly, Geyser and other servers, on Minecraft
**1.26.70**. Servers and players must be on that version.

## Setup

1. Put `beacon` from the [latest release](../../releases/latest) in an empty folder and run it once. It
   writes `beacon.toml` and stops.
2. List your servers in `beacon.toml`:

   ```toml
   [servers]
   lobby = "127.0.0.1:19133"
   survival = "127.0.0.1:19134"
   try = ["lobby"]              # where players join; the next one is used when it is down
   ```

3. Set up each server:

   | Server | Its port | Let Beacon log players in |
   |---|---|---|
   | BDS | `server-port=19133` in `server.properties` | `online-mode=false` |
   | BDS with Endstone 0.12+ | the same | [see below](#endstone) |
   | Dragonfly | `Address` under `[Network]` | `AuthEnabled = false` under `[Server]` |
   | Geyser | `port` under `bedrock` | `validate-bedrock-login: false` |

   If you mix BDS with other kinds of servers, also set `block-network-ids-are-hashes=false` on BDS.
4. Start Beacon again and sign in with the link it prints. Use a new Microsoft account: it hosts your world
   on the Friends tab, and its friends see it there. Beacon also needs it to connect to your servers.

### Ports

Open these on Beacon's machine:

- **TCP 19132** (`bind`) for joining by IP. Bedrock's new connection starts over TCP, so UDP alone isn't enough.
- **UDP**, any port. To need only one, set `nethernet-udp-port = 19200` under `[advanced]` and open that.

**Nobody but Beacon may reach your servers**, since they no longer check logins themselves. On the same
machine, keep their ports closed. On another, allow only Beacon's IP: `ufw allow from <Beacon's IP>`.

### Endstone

Endstone can check Beacon's signature, so players keep their real XUID, permissions and IP:

1. Write the server as `survival = { address = "127.0.0.1:19134", forwarding = "endstone" }` and start Beacon.
2. Copy `endstone-forwarding.pem` from Beacon's folder to the server as `keys/forwarding_key.pem`.
3. Set `online-mode=true` in `server.properties`, and in `endstone.toml`:

   ```toml
   [proxies.endgate]
   enabled = true
   forwarding-key-file = "keys/forwarding_key.pem"
   ```

On older Endstone versions use the [xuidforward](https://github.com/ezchr/xuidforward) plugin. BDS without
Endstone can't learn a player's XUID, so permissions and allowlists by XUID don't work there. Dragonfly and
Geyser get it by themselves; a Go server can also check the signature with the [`forwarding`](forwarding)
package.

## Settings

Every setting is explained in `beacon.toml`. `reload` applies most changes without a restart and says which
need one. Some that are worth knowing:

- **Restarts:** players wait up to 60 seconds on Beacon while their server restarts (`hold`).
- **Resource packs:** each server can have its own packs, blocks and items. `resource-packs = "on-join"` gives
  a big pack only to those who go there.
- **Only the Friends tab:** `mode = "relayless"` sends players straight to your one server, which keeps
  `online-mode=true`. Then there are no Beacon commands or plugins.

## Commands

In game: everyone has `/server` and `/ping`. Admins have the ones below, moderators some of them; list both
by XUID in `beacon.toml`, or type `admin add <player>` in the console. The console has them all, without
the slash.

| | |
|---|---|
| `/glist` | who is where |
| `/send <player\|all\|current> <server>` | move players |
| `/kick`, `/ban`, `/banip`, `/mute <player> [time] [reason]` | for the whole network; `/unban`, `/unbanip`, `/unmute` lift them (`/kick` takes no time) |
| `/broadcast [on\|off]` | show or hide your world on the Friends tab |
| `/beacon reload` | read `beacon.toml` again |

The console also has `debug`, which writes a player's packets to a file, and `end`. `help` lists everything.

## More

- [Broadcasting](docs/broadcasting.md): more worlds, accounts and invites
- [Scraper](docs/scraper.md): find players to invite
- [Plugins](docs/plugins.md): install them, or write your own

<details>
<summary>Control port, for your own scripts</summary>

Beacon answers HTTP on `127.0.0.1:7777` (`control-port`), for programs on the same machine:

| | |
|---|---|
| `/ping?xuid=<xuid>` | a player's ping in ms |
| `/glist`, `/names` | who is on |
| `/moderation?cmd=ban+Steve+7d` | a moderation command |
| `/listing/on`, `/listing/off` | show or hide the worlds |
| `/close?message=<text>`, `/open` | close the network to everyone but staff |
| `/invites/start`, `/invites/stop` | Xbox invites |
| `/reload` | as in the console |

The rest is in [control.go](cmd/beacon/control.go).

</details>

<details>
<summary>Running it as a Linux service</summary>

Sign in once by hand, then create `/etc/systemd/system/beacon.service` and run
`systemctl enable --now beacon`:

```ini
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

</details>

<details>
<summary>Building it yourself</summary>

With Go 1.26 or newer: `go build ./cmd/beacon`. The program is in `cmd/beacon`, the relay in
`internal/bridge`, the plugin library in `plugin`, and what runs plugins in `internal/plugins`.

</details>

## Credits

The NetherNet relay began with [NetherConnect](https://github.com/GameParrot/netherconnect), broadcasting
with [MCXboxBroadcast](https://github.com/MCXboxBroadcast/Broadcaster). Settings and commands follow
[Velocity](https://github.com/PaperMC/Velocity). Beacon was called nether2rak; its `config.json` is
converted by itself.

MIT, see [LICENSE](LICENSE).
