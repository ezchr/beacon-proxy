# Beacon Proxy

A proxy for Minecraft: Bedrock Edition, like Velocity is for Java. It sits in front of your servers and

- **moves players between them** with `/server`, without leaving the game;
- **shows your network on the Friends tab**, so console players can join too;
- **lets players join by IP**.

It works with Bedrock Dedicated Server (BDS), Endstone, Dragonfly, Geyser and other servers, on Minecraft
**1.26.70**. Servers must be on that version, and players too unless you add
[a plugin for older ones](https://github.com/ezchr/beacon-multiversion).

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
   | BDS with Endstone 0.12+ | the same | [a few steps](docs/proxy.md#endstone) |
   | Dragonfly | `Address` under `[Network]` | `AuthEnabled = false` under `[Server]` |
   | Geyser | `port` under `bedrock` | `validate-bedrock-login: false` |

   If you mix BDS with other kinds of servers, also set `block-network-ids-are-hashes=false` on BDS.
4. Start Beacon again and sign in with the link it prints. Use a new Microsoft account: it hosts your world
   on the Friends tab, and its friends see it there. Beacon also needs it to connect to your servers.

Open **TCP 19132** and **UDP** on Beacon's machine ([ports](docs/proxy.md#ports)). **Nobody but Beacon may reach
your servers**, since they no longer check logins themselves: keep their ports closed.

Players can now join, and `/server` moves them. Every setting is explained in `beacon.toml`.

## Guides

- [Running the proxy](docs/proxy.md): ports, Endstone, commands, restarts, running it as a service
- [Broadcasting](docs/broadcasting.md): more worlds, accounts and invites
- [Scraper](docs/scraper.md): find players to invite
- [Plugins](docs/plugins.md): install them, or write your own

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
