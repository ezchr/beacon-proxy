# Scraper

`beacon scrape` joins a server, or a friend's world, as a normal player and writes down who is there, so
that Beacon can invite them. It needs an Xbox account of its own, not the one that hosts your world; it
asks you to sign in the first time.

Run it in Beacon's folder, in a second terminal:

```
beacon scrape play.example.com:19132     a server
beacon scrape -friend SomeGamertag       the world a friend has open
beacon scrape                            every world the account's friends have open
beacon worlds                            list those worlds
```

It runs until Ctrl+C, or until the server has been out of reach for a minute, and never writes a player twice. `beacon scrape -h` lists the other options.

Then, in Beacon's console:

```
invites start                            Xbox invites to the players it found
friendadd play.example.com:19132         friend requests to the players seen there
```

Both have `stop` and `status`, and skip players who are friends or have joined already.

Many servers forbid this, and Xbox restricts accounts that send many invites. Only use it where you may.
