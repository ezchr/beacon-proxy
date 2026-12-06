# The Friends tab

Beacon lists your server on the Friends tab of the players' Minecraft, as if an Xbox account were
hosting a world. Players see it once they are friends with that account, on any device: phones,
consoles, Windows.

## The hosting account

Beacon asks you to sign in the first time it runs; that account hosts the world. Use one made for
this, not your own. Its token is kept in `token.json`: keep that file private, it is a sign-in.

Players add the account as a friend in Minecraft or the Xbox app. Beacon accepts friend requests on
its own (`accept-friends = true` under `[broadcast]`), and once they are friends the world shows up.

## More than 30 players, and more accounts

A world on the Friends tab is an Xbox Live session, and a session holds at most **30 players**
(the host's account included). Beacon opens a new session for the same account when the current
one has one place left:

- The host's Friends-tab entry moves to the new session: new players join there.
- Players already in an older session keep showing it to their own friends, who can still join it
  while it has room. A session everyone has left closes.
- Invites always invite into the newest session, and a running invite loop carries on into a new
  one by itself.

Players who join by IP address don't count. `show-max-players` only changes the number shown.

To reach more players from the Friends tab, list more worlds: each extra Xbox account broadcasts
your servers as one more world. Players still end up on the same servers
together, whichever world they joined from. Extra accounts also help with the other limit: an
account can have at most **1000 friends**.

Add one with:

```
beacon accounts add alt1
```

It asks you to sign in with another Xbox account, makes it and the main account friends, and adds
it to `beacon.toml`. Restart Beacon to start its broadcast. See them all with:

```
beacon accounts list
```

which shows each account's friend count and warns when one is nearly full. `beacon accounts remove
alt1` takes one out again (its sign-in is kept as `tokens/alt1.json.removed`).

## One world per server

With [several servers](features.md#moving-between-servers-relay-mode), each world can lead to its own
server: set `server` on it to one of the names under `[servers]`. Without it, a world leads to the
first server in `try`, as before.
Players who join through that world land there first, and can still move with `/server`. Players
who join through a friend in that world land there too, and players who join by IP address land
on the first server in `try`.

```toml
[broadcast]
host-name = "My Survival"
server = "survival"

[[broadcast.extra]]
name = "minigames"
token-file = "tokens/minigames.json"
host-name = "My Minigames"
server = "minigames"
```

A player stays in the world they joined until they leave, wherever `/server` takes them, so their
friends keep seeing them there.

## Settings

Under `[broadcast]` in `beacon.toml`:

| Setting | Meaning |
|---|---|
| `name` | the world's name in `/broadcast` and the control API; default `main` (extra worlds use their own `name`) |
| `world-name` | the world's title on the Friends tab; default: the `motd` (the server list keeps the `motd`) |
| `host-name` | the name shown as the world's host; default: the `motd` |
| `server` | the server players joining through this world land on first; default: the first in `try` |
| `player-count` | what the world's player count shows: `world` (players who joined through it, the default), `server` (everyone on its server) or `network` (everyone on every server); each extra world can set its own. A world still holds at most 30 players who joined through it |
| `admins` | XUIDs (not gamertags) of the players who may use the admin commands: `/glist`, `/send`, `/broadcast`, moderation. Beacon writes each one's gamertag after it as a comment and keeps it up to date |
| `moderators` | XUIDs of moderators: `/kick`, `/unmute`, `/mutelist`, `/banlist`, and `/ban` and `/mute` for up to 1 day, unbanning only their own bans |
| `accept-friends` | accept friend requests automatically |
| `listing-toggle` | lets admins hide worlds from the Friends tab with `/broadcast` (see below) |

## Hiding worlds

With `listing-toggle = true`, admins can take worlds off the Friends tab and put them back:

| Command | |
|---|---|
| `/broadcast` | list every world and whether it is shown |
| `/broadcast off` / `/broadcast on` | hide or show every world |
| `/broadcast off <world>` / `/broadcast on <world>` | hide or show one world, by its `name` |

Players already in a hidden world stay, and joining by IP address keeps working. The same works in
the console (without the slash) and on the [control API](control-api.md) (`/listing/off?world=NAME`).
Beacon remembers which worlds are hidden across restarts.

## Inviting players

Beacon can send Xbox invites to the world: to the players [`beacon scrape`](scraper.md) found
(`invites start` in the console), or to the hosting account's own friends through the
[control API](control-api.md) (`/invites/friends/start`).

Send invites sparingly: Xbox Live rate-limits them, and accounts that send too many can be
restricted.

## Hosting behind a home router (no open ports)

Tested 2026-12-06 with Beacon (relay mode, backend on 127.0.0.1) on a home PC with no ports forwarded:

- Beacon asks Xbox for ICE servers (`Signaling_TurnAuth_v1_0` over messaging signaling) and gathers
  with them, so its answer carries `srflx` candidates (its public address from Microsoft's STUN).
- A player on another network (a public-IP server) joined from the Friends tab: ICE connected on
  Beacon's outbound check (the far side saw Beacon as `prflx`), no forwarding needed. A LAN player
  connected over `host` candidates.
- No `relay` candidates are gathered: the Xbox answer lists `stun:` and `turn:relay.communication.microsoft.com:3478`,
  but pion/go-nethernet produced no TURN allocation (a relay-only test dialer gathered zero
  candidates and timed out). So a join where both sides sit behind symmetric NAT/CGNAT only works if
  the player's own game gets a TURN relay (the Windows game does use Microsoft TURN).
- The messaging id (PmsgId) is not stable: every sign-in (each Beacon start) gets a new one from the
  `pmid` claim of a fresh MC token, also for the same token file.
- Relayless mode behind a home router: the backend answers itself, and BDS (26.65) and Geyser's
  built-in signaling offer only `host` candidates (no STUN). A player with a public address still
  gets in (the backend's check punches out), but a player behind NAT is only given private
  addresses. Relay mode is the one that works behind a closed router; for relayless, forward the
  backend's UDP port and publish it (BDS `server-udp-ports=<public ip>:<port>:<port>`, Geyser
  `-DgeyserAdvertiseAddresses`).
