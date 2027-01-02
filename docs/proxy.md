# Running the proxy

The first setup is in the [README](../README.md). This is what comes after it.

## Where players go

- **Joining:** `try` lists the servers players join, in order. The first one that is up is used.
- **By address:** `[forced-hosts]` sends players who join by a certain address to servers of your choice.
- **Moving:** players use `/server`, staff `/send`, and plugins can move them too.
- **A server restarts:** its players wait on Beacon for up to 60 seconds (`hold`) and are put back. After that
  they go to the next server in `try`.
- **Beacon restarts:** everyone is disconnected, so use `reload` for changes where you can.

## Ports

Open these on Beacon's machine:

- **TCP 19132** (`bind`) for joining by IP. Bedrock's new connection starts over TCP, so UDP alone isn't enough.
- **UDP**, any port. To need only one, set `nethernet-udp-port = 19200` under `[advanced]` and open that.
- **UDP 19132** (`bind`) too with a plugin for [older game versions](plugins.md#players-on-other-game-versions).

**Nobody but Beacon may reach your servers**, since they no longer check logins themselves. On the same
machine, keep their ports closed. On another, allow only Beacon's IP: `ufw allow from <Beacon's IP>`.

## Endstone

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
Geyser get it by themselves; a Go server can also check the signature with the [`forwarding`](../forwarding)
package.

## PocketMine

PocketMine forks see Beacon's IP and no XUID. The [BeaconPM](https://github.com/ezchr/BeaconPM) plugin gives
them the real ones.

## Settings

Every setting is explained in `beacon.toml`. `reload` applies most changes without a restart and says which
need one. Some that are worth knowing:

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

## Control port, for your own scripts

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

The rest is in [control.go](../cmd/beacon/control.go).

## Running it as a Linux service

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
