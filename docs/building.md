# Building from source

Releases include ready-made binaries; you only need this to change Beacon.

Needs Go 1.26 or newer.

```
git clone https://github.com/ezchr/beacon-proxy
cd beacon-proxy
go build -o beacon ./cmd/beacon
go test ./...
```

For other systems set `GOOS` and `GOARCH`, for example
`GOOS=windows GOARCH=amd64 go build -o beacon.exe ./cmd/beacon`

## Layout

| Folder | |
|---|---|
| `cmd/beacon` | the beacon program: startup, `beacon.toml`, console, commands, Friends-tab broadcasting, invites, the control API |
| `forwarding` | the forwarding claim and the check servers run on it; the one package meant for other projects |
| `internal/bridge` | the relay: client and server connections, server switching, joining by address |
| `internal/proxy` | Minecraft login and packet handling between a player and a server |
| `internal/xbl`, `internal/session` | Xbox Live: sign-in, sessions, friends, invites |
| `internal/signaling`, `internal/messaging` | NetherNet signaling over Xbox Live |
| `internal/scraper`, `internal/worlds` | `beacon scrape` and `beacon worlds` |
| `internal/invitequeue` | the lists the scraper writes and invites read |
| `docs` | these pages |

`tools/` holds development tools; see [tools/README.md](../tools/README.md).

## The gophertunnel fork

Beacon builds with the ezchr/gophertunnel fork (`replace` in go.mod). Field names that differ from
upstream gophertunnel (the wire format is the same):

| Here | Upstream | What it does |
|---|---|---|
| `ResourcePacksInfo.ResourcePackRequired` | `TexturePackRequired` | players must download the server's packs to join (Mojang's name, bedrock-protocol-docs); only changes the download dialog's buttons |

`ResourcePackStack.TexturePackRequired` keeps its name (Mojang's too) with a clearer comment: it turns
off the player's own global resource packs while on the server; false keeps them on underneath the
server's. Upstream gives the two flags one name although they do different things; Beacon used to copy
the first into the second, so a server that required its packs also turned players' own packs off
(`keep-player-packs` now keeps them apart). Code ported from upstream needs the new name.

## Resource packs: what a client keeps

- A client keeps every server pack it downloaded, keyed on uuid + version, and never downloads the same
  uuid + version again. A pack changed without a new version stays old on every client that has it, so
  Beacon serves such a pack under a version of its own (internal/bridge/packversion.go). The game keeps
  each version part in 16 bits: a patch above 65535 fails the join with "Block" before the pack screen.
- The pack list (ResourcePacksInfo), the stack and the server's StartGame/items must come from the same
  moment: a join that got the new list with the old stack and blocks (between Beacon reading a server's
  new list and learning the rest) was where clients sat at the pack screen until they dropped. refresh
  now learns everything before the new list counts, and the union's stack always names the versions
  its list gives.
- Players are sent to join again for new packs only on the way to the server whose packs changed
  (switchSession.packsChanged compares the packs the client got with what a join would give now).
- A client sent to join again sits on the download dialog until the player clicks; Beacon drops a pack
  screen after 5 minutes.
