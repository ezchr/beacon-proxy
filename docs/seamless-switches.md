# Server switches without the dimension screen

The `seamless-switches` setting (on by default) replaces the fake dimension round trip on same-dimension `/server` transfers with a short camera fade. It uses Beacon's existing login, compatibility checks and entity/item/block rewriting.

```toml
[advanced]
seamless-switches = true
```

Run `/beacon reload` after changing the setting. It applies to the next server switch, including connections that are already online. Set it to `false` to keep the original transfer path. Turning it off and reloading is the rollback; running transfers finish on their selected path. Installing a binary with this support requires one normal Beacon restart.

Before destination packets are forwarded, Beacon removes the old entities, player list, mounts, boss bars, scoreboards, waypoints, effects, weather and open forms/windows. It replaces every remembered old column with an empty, biome-only column. That also clears columns the destination never sends. Old backend packets and pending sub-chunk replies are serialized with the reset so they cannot recreate old entities or wipe destination terrain afterward.

The backend gets the loading-state notifications and initialization packets it needs without displaying a synthetic dimension screen to the client. Movement stays blocked until the backend has spawned the player and destination terrain has actually been written to the client. Both whole-column servers and sub-chunk request servers are supported. Later saved-position corrections from a backend, such as Geyser, move the terrain wait to that location.

The black overlay is refreshed every 200 ms only while the spawn or terrain is pending; each refresh holds black for 1.5 s, so a client that gets packets in bursts does not start fading out between two refreshes. Once ready, Beacon sends one short fade out (Bedrock's 0.5 s minimum), so the long hold does not delay the release. It does not remove the terrain/input safety wait.

If destination terrain is not ready within 20 seconds after the backend spawn, Beacon falls back to its existing dimension transfer on the same backend connection. Real dimension changes, split-screen sessions and dead-player transfers keep the original path. Chunk tracking stores coordinates only: the columns the client holds from the current server, pruned as the server's view moves. No terrain cache is introduced.

Protocol fixtures cover entity removal, mount unlinking, clearing overlapping and destination-absent columns, delayed sub-chunks, whole columns, saved-position changes, late old-backend packets, timeout fallback, compatibility rejection, disabling the setting, and real dimension changes. Rendering and interaction still need a real Bedrock client trial: switch both ways, inspect reused entity IDs and overlapping terrain, walk, fight, open containers, and repeat.
