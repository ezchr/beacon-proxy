# Broadcasting on the Friends tab

Beacon shows your server on the Friends tab of everyone who is friends with the Xbox account you signed
in with, on every device. Use an account made for this. Its sign-in is kept in `token.json`: keep that
file private.

Friend requests are accepted on their own (`accept-friends`). An account can have 1000 friends.

## More worlds

One world holds 30 players who joined through it. When it is nearly full, Beacon opens the next one on
the same account by itself. Players who join by IP don't count.

For more friends, or a world for each server, add accounts:

```
beacon accounts add minigames       signs in and writes the section below
beacon accounts list                all accounts and their friend counts
beacon accounts remove minigames
```

```toml
[[broadcast.extra]]
name = "minigames"
token-file = "tokens/minigames.json"
host-name = "My Minigames"
server = "minigames"                # where players of this world start; they can still use /server
```

Restart Beacon after adding one.

## Hiding a world

`/broadcast off` takes every world off the Friends tab and `/broadcast on` puts them back; add a name for
one world. Players who are on stay on. The console has the same command, without the slash.

## Inviting players

In the console, `invites start` sends Xbox invites to the players [`beacon scrape`](scraper.md) found, and
`friendadd <server>` sends friend requests to those seen on a server. Both have `stop` and `status`. Go
slowly: Xbox restricts accounts that send too many.

## Home routers

In `mode = "relay"` most players can join from the Friends tab without port forwarding. If some can't, set
`nethernet-udp-port = 19200` under `[advanced]` and forward that UDP port. In `mode = "relayless"`, forward
your server's own UDP port.
