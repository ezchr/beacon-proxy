package bridge

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/text"
)

// Moving a player to another server without a reconnect, ported from WaterdogPE
// (SwitchDownstreamHandler, TransferCallback, PlayerRewriteUtils). The client can't be sent a second
// StartGame, so the relay logs the player into the new server itself, then:
//
//  1. Undoes what the old server gave the client (entities, players, boss bars, scoreboards, effects,
//     open windows, fog, input locks, hidden HUD, weather) and applies the new server's game mode,
//     difficulty, game rules and time.
//  2. Sends the client through two dimension changes (Bedrock only rebuilds its world on one, and
//     refuses one into the dimension it is in): first to another dimension, with empty chunks, then
//     into the new server's dimension. The new server's packets wait in a queue until the first change
//     is done, then flow; the second change finishes on the client's acknowledgement.
//  3. Tells the new server the player is initialised once it spawned them.

const transferTimeout = 60 * time.Second

type transfer struct {
	from     string // the server the player came from
	start    time.Time
	answered time.Duration // until the new server's StartGame
	phase1   time.Duration // until the client left the old world
	phase2   time.Duration // until it was in the new one
	l        *link
	target   int32 // the new server's dimension
	spawn    mgl32.Vec3
	rot      mgl32.Vec2

	// reattach marks putting a held player back on their server (hold.go): no dimension change.
	// held is how long they waited for it.
	reattach      bool
	held          time.Duration
	seamless      bool
	fallback      atomic.Bool
	released      atomic.Bool
	spawnReady    chan struct{}
	groundColumns map[[2]int32]bool // seamless ground already forwarded, guarded by s.mu

	mu         sync.Mutex
	phase      int // 1: waiting for the first dimension change, 2: for the second, 0: done
	queueing   bool
	queue      [][]byte
	wired      bool // the client's packets go to the new server
	playStatus bool
	finalized  bool
	timer      *time.Timer
	// ground is closed once the server's own sub-chunks for the spawn column have passed, on a
	// server that sends them on request (nil otherwise): see phase2Done.
	ground chan struct{}
}

const (
	dimOverworld = 0
	dimNether    = 1
	dimEnd       = 2
)

// otherDimension is the dimension to pass through: the target itself when the client is elsewhere.
func otherDimension(from, to int32) int32 {
	if from == to {
		if from == dimOverworld {
			return dimNether
		}
		return dimOverworld
	}
	return to
}

// switchTo moves the player to server. reason is why their old server sent them away, if it did.
// serverDownMessage is what a player reads when their server ended and no other one answers:
// usually a restart.
const serverDownMessage = "The server is restarting. Join again in a minute."

func (s *switchSession) switchTo(server ServerConfig, reason string) {
	s.switchToElse(server, reason, false, nil)
}

// switchToElse is switchTo; see requestSwitchElse.
func (s *switchSession) switchToElse(server ServerConfig, reason string, told bool, orElse func()) {
	defer s.recoverSession("switchTo")
	if !s.tryMove(server, reason, told) {
		return
	}
	if orElse != nil {
		orElse()
		return
	}
	s.disconnect(serverDownMessage)
}

// tryMove moves the player to server. It reports true when that failed and they have no server left.
func (s *switchSession) tryMove(server ServerConfig, reason string, told bool) (stranded bool) {
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	s.mu.Lock()
	busy := s.transfer != nil
	already := reason == "" && s.cur != nil && strings.EqualFold(s.cur.server.Name, server.Name)
	s.mu.Unlock()
	if busy || already {
		return false // a second /server while the first move runs, or one to where the player already is
	}
	if !server.Allows(s.id.XUID) {
		s.message("<red>%s</red>", closedServerMessage)
		return false
	}
	if h := pluginHooks(); h != nil {
		to, deny, refused := h.BeforeSwitch(s.playerInfo(), server.Name, reason)
		if refused {
			if deny != "" {
				s.say(deny)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return (s.cur == nil || isClosed(s.cur)) && s.hold == nil
		}
		if !strings.EqualFold(to, server.Name) {
			other := s.n.server(to)
			if other == nil || !other.Allows(s.id.XUID) || !other.Accepts(s.proto) {
				s.log.Warn("network: a plugin sent the player to a server they can't join, using the first one", "server", to, "instead", server.Name)
			} else if s.serverName() == other.Name && reason == "" {
				return false
			} else {
				server = *other
			}
		}
	}
	start := time.Now()
	if reason != "" && !told {
		s.kickReason(reason)
	}
	if s.host == nil && s.packsOutdated(server) {
		// The client has this server's packs, but an older version (the server restarted with
		// new ones since this login): it joins again first and downloads them on the way, instead
		// of landing and being sent to join again from there.
		s.packRejoin(server, time.Second)
		return false
	}
	if s.n.packRejoinNeeded(server, s.packsFor) {
		// Its resource packs are given only to players joining to go there: the client joins
		// again for them (every move comes here: /server, /send, menus, moves away).
		s.packRejoin(server, time.Second)
		return false
	}
	s.message("<grey>Connecting you to %s...</grey>", server.Name)
	l, err := s.openLink(server, false)
	if err == nil {
		select {
		case <-l.started:
		case <-l.closed:
			err = l.err
		case <-time.After(backendDialTimeout):
			l.close()
			err = fmt.Errorf("no answer")
		case <-s.ctx.Done():
			l.close()
			return false
		}
	}
	if err != nil {
		s.log.Warn("network: move failed", "server", server.Name, "err", err)
		s.mu.Lock()
		// A held player (hold.go) still has their own server to wait for.
		gone := (s.cur == nil || isClosed(s.cur)) && s.hold == nil
		s.mu.Unlock()
		// The technical reason is in the log above; players get a plain one.
		if gone {
			return true
		}
		s.message("<red>%s is not reachable right now. Try again in a minute.</red>", server.Name)
		return false
	}
	if s.moveWithLink(l, server, start, time.Since(start)) {
		return false
	}
	s.mu.Lock() // refused: its settings don't fit this client
	defer s.mu.Unlock()
	return (s.cur == nil || isClosed(s.cur)) && s.hold == nil && s.transfer == nil
}

// moveWithLink moves the player onto l, a link to server that just sent its StartGame, through the
// dimension changes. It reports false when the client can't be moved there (l is closed then).
// s.switchMu held.
func (s *switchSession) moveWithLink(l *link, server ServerConfig, start time.Time, answered time.Duration) bool {
	s.forwardMu.Lock()
	unlockForward := sync.OnceFunc(s.forwardMu.Unlock)
	defer unlockForward()
	sg := l.startGame
	if sg.ClientSideGeneration && !strings.EqualFold(server.Name, s.loginServer) {
		s.log.Warn("network: the server leaves its far chunks to the client, which has another server's world: they stay empty", "server", server.Name, "joinedOn", s.loginServer)
	}
	bp, bm, perr := s.n.serverPalette(sg.Blocks, s.palette, sg.UseBlockNetworkIDHashes)
	s.mu.Lock()
	old := s.cur
	if old != nil {
		if bad := incompatible(old.startGame, sg); bad != "" {
			s.mu.Unlock()
			l.close()
			s.log.Warn("network: move refused, the servers' StartGame settings differ", "server", server.Name, "differences", bad)
			s.message("<red>Can't move you to %s: its settings are incompatible.</red>", server.Name)
			return false
		}
	}
	if perr != nil {
		s.mu.Unlock()
		l.close()
		s.message("<red>Could not connect to %s: %s</red>", server.Name, perr)
		return false
	}
	// The player was waiting for their server (hold.go): this move takes over.
	held := s.endHoldLocked()
	sg.Blocks = nil // the palette has them; the next move only compares settings
	if bm != nil {
		for _, name := range bp.custom {
			if _, ok := s.palette.index[blockState{Name: name, Properties: encodeProperties(nil)}]; !ok && !s.paletteHas(name) {
				s.log.Warn("network: the new server has a custom block this player's client doesn't know, it shows as air", "server", server.Name, "block", name)
			}
		}
	}
	l.rw = newRewriter(sg.EntityRuntimeID, sg.EntityUniqueID, s.clientRID, s.clientUID, bm)
	s.setItems(l)
	if s.canSwitchSeamlessly(sg) {
		return s.moveSeamlesslyLocked(l, old, server, start, answered, held)
	}
	t := &transfer{from: nameOf(old), start: start, answered: answered, l: l, target: sg.Dimension, spawn: sg.PlayerPosition, rot: mgl32.Vec2{sg.Pitch, sg.Yaw}, phase: 1, queueing: true}
	s.transfer = t
	s.cur = l
	if s.n.usesRequestMode(server.Name) {
		s.settleLocked(sg.PlayerPosition) // see settle.go
	} else {
		s.settling.Store(false)
	}
	s.forgetColumns()
	var injects []packet.Packet
	injects = append(injects, s.resetClientLocked(sg)...)
	newDim := otherDimension(s.dimension, sg.Dimension)
	s.dimension = newDim
	s.forgetSwitchChunks()
	s.mu.Unlock()

	if old != nil {
		old.close()
	}
	if held {
		s.sendClient(holdTitleClear()...)
	}
	s.log.Info("network: moving player", "from", nameOf(old), "to", server.Name, "blocksRenumbered", bm != nil)
	if s.host == nil {
		s.followHost(nameOf(old), server) // split-screen players on the same server come along
	}
	s.setBackendPing(l) // the server leg counts in /ping only for a server on another machine
	go s.readBackend(l, false)
	_ = l.c.WritePacket(&packet.RequestChunkRadius{ChunkRadius: s.chunkRadius, MaxChunkRadius: s.maxRadius})

	t.timer = time.AfterFunc(transferTimeout, func() {
		defer s.recoverSession("move timeout")
		t.fail(s, "timed out")
	})
	s.sendClient(injects...)
	if newDim != sg.Dimension {
		fake := sg.PlayerPosition.Add(mgl32.Vec3{2000, 0, 2000})
		s.sendClient(s.position(fake, t.rot))
		s.sendClient(s.dimensionChange(newDim, fake, true, s.subChunkMode)...)
	} else {
		// The client is in another dimension already: one change, straight into the target.
		s.sendClient(s.position(sg.PlayerPosition, t.rot))
		s.sendClient(s.dimensionChange(newDim, sg.PlayerPosition, false, false)...)
		unlockForward() // phase1Done takes the forwarding lock while draining the queue
		t.dimChangeDone(s)
	}
	return true
}

func nameOf(l *link) string {
	if l == nil {
		return ""
	}
	return l.server.Name
}

func isClosed(l *link) bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

func (s *switchSession) paletteHas(name string) bool {
	for _, c := range s.palette.custom {
		if c == name {
			return true
		}
	}
	return false
}

// incompatible lists the StartGame settings a client locks at its first join that two servers
// disagree on (WaterdogPE's StartGameSettings).
func incompatible(a, b *packet.StartGame) string {
	if a == nil || b == nil {
		return ""
	}
	var d []string
	// The rewind history size is not compared: every client gets the network's largest at its
	// first join (union.rewind).
	if a.PlayerMovementSettings.ServerAuthoritativeBlockBreaking != b.PlayerMovementSettings.ServerAuthoritativeBlockBreaking {
		d = append(d, "server authoritative block breaking")
	}
	if a.ServerAuthoritativeInventory != b.ServerAuthoritativeInventory {
		d = append(d, "server authoritative inventory")
	}
	// Block network id hashes are not compared: the relay renumbers a server that uses them.
	return strings.Join(d, ", ")
}

// resetClientLocked undoes the old server's state on the client and applies the new server's
// StartGame settings. s.mu held.
func (s *switchSession) resetClientLocked(sg *packet.StartGame) []packet.Packet {
	var out []packet.Packet
	if s.dead {
		s.dead = false
		s.proxyRespawn = true
		out = append(out, &packet.Respawn{Position: sg.PlayerPosition, State: packet.RespawnStateReadyToSpawn, EntityRuntimeID: s.clientRID})
	}
	out = append(out, s.clearClientLocked()...)
	if s.cur != nil {
		// The client gets only settings drawn from this StartGame: a plugin that inspects them must
		// learn the new server's game mode (and that the old server's flight is gone) from it too.
		s.insp.server(s.cur.server.Name, sg)
	}
	return append(out, startGameSettings(sg)...)
}

// clearClientLocked undoes what the player's server gave the client: its entities, players, boss
// bars, waypoints, scoreboards, fog, input locks, hidden HUD, open windows, effects and weather.
// s.mu held.
func (s *switchSession) clearClientLocked() []packet.Packet {
	var out []packet.Packet
	for ridden, rider := range s.links {
		out = append(out, &packet.SetActorLink{EntityLink: protocol.EntityLink{RiddenEntityUniqueID: ridden, RiderEntityUniqueID: rider, Type: protocol.EntityLinkRemove}})
	}
	clear(s.links)
	for id := range s.bossBars {
		out = append(out, &packet.BossEvent{BossEntityUniqueID: id, EventType: packet.BossEventHide})
	}
	clear(s.bossBars)
	if len(s.waypoints) > 0 {
		// Locator bar waypoints stay on the client until removed, pointing at players of the old server.
		lb := &packet.LocatorBar{}
		for id := range s.waypoints {
			lb.Waypoints = append(lb.Waypoints, protocol.LocatorBarWaypoint{GroupHandle: id, Action: protocol.WaypointActionRemove})
		}
		out = append(out, lb)
		clear(s.waypoints)
	}
	if len(s.players) > 0 {
		pl := &packet.PlayerList{}
		for id := range s.players {
			pl.Entries = append(pl.Entries, protocol.PlayerListEntry{ActionType: protocol.PlayerListActionRemove, UUID: id})
		}
		out = append(out, pl)
		clear(s.players)
	}
	for id := range s.entities {
		if id != s.clientUID {
			out = append(out, &packet.RemoveActor{EntityUniqueID: id})
		}
	}
	clear(s.entities)
	if len(s.scores) > 0 {
		sc := &packet.SetScore{}
		for _, e := range s.scores {
			sc.Entries = append(sc.Entries, protocol.ScoreboardEntry{EntryID: e.EntryID, ObjectiveName: e.ObjectiveName, IdentityType: protocol.ScoreboardIdentityRemove})
		}
		out = append(out, sc)
		clear(s.scores)
	}
	for name := range s.objectives {
		out = append(out, &packet.RemoveObjective{ObjectiveName: name})
	}
	clear(s.objectives)
	if s.fog {
		out = append(out, &packet.PlayerFog{})
		s.fog = false
	}
	if s.inputLocks != 0 {
		out = append(out, &packet.UpdateClientInputLocks{})
		s.inputLocks = 0
	}
	if len(s.hiddenHud) > 0 {
		h := &packet.SetHud{Visibility: packet.HudVisibilityReset}
		for e := range s.hiddenHud {
			h.Elements = append(h.Elements, e)
		}
		out = append(out, h)
		clear(s.hiddenHud)
	}
	for id, typ := range s.containers {
		out = append(out, &packet.ContainerClose{WindowID: id, ContainerType: typ, ServerSide: true})
	}
	clear(s.containers)
	// ContainerClose can't close the player's own inventory: being put to sleep closes everything.
	out = append(out, s.flags(map[uint32]bool{protocol.EntityDataFlagSleeping: true}))
	for e := int32(0); e <= 37; e++ {
		out = append(out, &packet.MobEffect{EntityRuntimeID: s.clientRID, Operation: packet.MobEffectRemove, EffectType: e})
	}
	out = append(out, &packet.SetActorData{EntityRuntimeID: s.clientRID, EntityMetadata: protocol.EntityMetadata{
		protocol.EntityDataKeyEffectAmbience: byte(0), protocol.EntityDataKeyEffectColor: int32(0), protocol.EntityDataKeyAuxValueData: int16(0),
	}})
	out = append(out,
		&packet.LevelEvent{EventType: packet.LevelEventStopThunderstorm},
		&packet.LevelEvent{EventType: packet.LevelEventStopRaining, EventData: 10000},
	)
	return out
}

// startGameSettings applies a server's StartGame settings to a client that joined another server.
func startGameSettings(sg *packet.StartGame) []packet.Packet {
	var out []packet.Packet
	mode := sg.PlayerGameMode
	if mode == packet.GameTypeDefault {
		mode = sg.WorldGameMode
	}
	out = append(out,
		&packet.SetPlayerGameType{GameType: mode},
		&packet.SetDifficulty{Difficulty: uint32(sg.Difficulty)},
		&packet.GameRulesChanged{GameRules: sg.GameRules},
		&packet.SetTime{Time: int32(sg.Time)},
	)
	return out
}

// flags is a SetActorData for the player that sets the given entity flags (all others off).
func (s *switchSession) flags(set map[uint32]bool) packet.Packet {
	var one, two int64
	for f, on := range set {
		if !on {
			continue
		}
		if f < 64 {
			one |= 1 << f
		} else {
			two |= 1 << (f - 64)
		}
	}
	return &packet.SetActorData{EntityRuntimeID: s.clientRID, EntityMetadata: protocol.EntityMetadata{
		protocol.EntityDataKeyFlags: one, protocol.EntityDataKeyFlagsTwo: two,
	}}
}

func (s *switchSession) position(pos mgl32.Vec3, rot mgl32.Vec2) packet.Packet {
	return &packet.MovePlayer{EntityRuntimeID: s.clientRID, Position: pos, Pitch: rot[0], Yaw: rot[1], HeadYaw: rot[1], Mode: packet.MoveModeReset}
}

// dimensionChange is a dimension change, with empty chunks around pos if chunks is set, and the
// server-sent acknowledgement newer clients wait for.
func (s *switchSession) dimensionChange(dim int32, pos mgl32.Vec3, chunks, requestMode bool) []packet.Packet {
	out := []packet.Packet{
		&packet.ChangeDimension{Dimension: dim, Position: pos, Respawn: true},
		&packet.StopSound{StopAll: true},
	}
	if chunks {
		cx, cz := int32(math.Floor(float64(pos[0])))>>4, int32(math.Floor(float64(pos[2])))>>4
		out = append(out, &packet.NetworkChunkPublisherUpdate{Position: protocol.BlockPos{int32(pos[0]), int32(pos[1]), int32(pos[2])}, Radius: 3 << 4})
		for x := int32(-3); x <= 3; x++ {
			for z := int32(-3); z <= 3; z++ {
				out = append(out, emptyChunk(cx+x, cz+z, dim, requestMode))
			}
		}
	}
	out = append(out, &packet.PlayerAction{EntityRuntimeID: s.clientRID, ActionType: protocol.PlayerActionDimensionChangeDone})
	return out
}

// emptyChunk is an empty chunk, in sub-chunk request mode if requestMode (the mode of the server
// the client is about to get chunks from).
func emptyChunk(x, z, dim int32, requestMode bool) packet.Packet {
	pk := &packet.LevelChunk{Position: protocol.ChunkPos{x, z}, Dimension: dim}
	if requestMode {
		limit := int32(23)
		switch dim {
		case dimNether:
			limit = 7
		case dimEnd:
			limit = 15
		}
		pk.SubChunkLimit = protocol.Option(limit)
		return pk
	}
	pk.SubChunkCount = 1
	pk.RawPayload = emptyChunkData(dim)
	return pk
}

// emptyChunkData is one empty sub-chunk, air biomes for every section of the dimension and no border
// blocks: the smallest chunk clients accept (WaterdogPE's fake chunk).
func emptyChunkData(dim int32) []byte {
	sections := 24
	switch dim {
	case dimNether:
		sections = 8
	case dimEnd:
		sections = 16
	}
	b := bytes.NewBuffer(nil)
	b.WriteByte(8) // sub-chunk version
	b.WriteByte(0) // no storages
	b.WriteByte(1<<1 | 1)
	b.Write(make([]byte, 512))
	_ = protocol.WriteVarint32(b, 1)
	_ = protocol.WriteVarint32(b, 0)
	for i := 1; i < sections; i++ {
		b.WriteByte(127<<1 | 1) // same as the previous section
	}
	b.WriteByte(0) // border blocks
	return b.Bytes()
}

func airSubChunks(req *packet.SubChunkRequest) packet.Packet {
	pk := &packet.SubChunk{Dimension: req.Dimension, Position: req.Position}
	offsets := req.Offsets
	if len(offsets) == 0 {
		offsets = []protocol.SubChunkOffset{{0, 0, 0}}
	}
	for _, o := range offsets {
		pk.SubChunkEntries = append(pk.SubChunkEntries, protocol.SubChunkEntry{
			Offset: o, Result: protocol.SubChunkResultSuccessAllAir,
			HeightMapType: protocol.HeightMapDataHasData, HeightMapData: protocol.Option(protocol.HeightMap{}),
			RenderHeightMapType: protocol.HeightMapDataNone,
		})
	}
	return pk
}

// dimChangeDone handles the client finishing a dimension change. It reports whether the
// acknowledgement belonged to the move (and must not reach the server).
func (t *transfer) dimChangeDone(s *switchSession) bool {
	t.mu.Lock()
	switch t.phase {
	case 1:
		t.phase = 2
		t.phase1 = time.Since(t.start)
		t.mu.Unlock()
		t.phase1Done(s)
		return true
	case 2:
		t.phase = 0
		t.phase2 = time.Since(t.start)
		t.mu.Unlock()
		t.phase2Done(s)
		return true
	}
	t.mu.Unlock()
	return false
}

func (t *transfer) inPhase1() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.phase == 1
}

// phase1Done: the client is out of the old world. Freeze it, take it into the target dimension and
// let the new server's packets through.
func (t *transfer) phase1Done(s *switchSession) {
	s.forwardMu.Lock()
	defer s.forwardMu.Unlock()
	s.sendClient(s.flags(map[uint32]bool{protocol.EntityDataFlagNoAI: true, protocol.EntityDataFlagBreathing: true, protocol.EntityDataFlagHasGravity: true}))
	s.sendClient(&packet.UpdateClientInputLocks{Locks: inputLockCamera | inputLockMovement})
	// Everything the client's answers to the second dimension change depend on is set up before
	// that change is sent. The client asks for the placeholder sub-chunks within milliseconds;
	// before, the placeholders were only marked after the send, so those requests could reach the
	// new server, which hasn't put the player in its world yet and never answers them: the client
	// sat on the loading screen with no chunk under it. The ground channel likewise has to exist
	// before the client can acknowledge the change, or phase2Done unfroze over a hole.
	requestMode := s.n.usesRequestMode(t.l.server.Name)
	s.mu.Lock()
	cur := s.dimension
	s.placeholders = nil
	if cur != t.target && requestMode {
		s.markPlaceholders(t.spawn) // see placeholders.go
	}
	if requestMode {
		t.mu.Lock()
		t.ground = s.awaitSpawnColumnLocked(t.spawn) // see phase2Done
		t.mu.Unlock()
	}
	s.subChunkMode = requestMode
	dim := cur
	if cur != t.target {
		s.dimension = otherDimension(cur, t.target)
		dim = s.dimension
	}
	s.mu.Unlock()
	if cur != t.target {
		fake := t.spawn.Add(mgl32.Vec3{-2000, 0, -2000})
		s.sendClient(s.position(fake, t.rot))
		s.sendClient(s.dimensionChange(dim, t.spawn, true, requestMode)...)
	}
	// The client now changes dimension again. Clients drop chunks that arrive while they do, so
	// the new server's packets stay queued (in order) until it confirmed the new world
	// (phase2Done) and arrive once. Before, they were sent now and the spawn chunks again after,
	// and again twice more after that: the chunks visibly loaded several times.
	t.mu.Lock()
	t.wired = true
	t.mu.Unlock()
	if cur == t.target {
		s.flushMoveQueue(t) // no second dimension change: nothing to wait for
	}
}

// flushMoveQueue sends the packets the move held back, in order, and stops holding. forwardMu held.
func (s *switchSession) flushMoveQueue(t *transfer) {
	s.mu.Lock()
	t.mu.Lock()
	q := t.queue
	t.queue, t.queueing = nil, false
	t.mu.Unlock()
	s.mu.Unlock()
	if len(q) > 0 {
		s.forwardHeld(t.l, q)
	}
}

// spawnGroundWait is the longest a player stays frozen at the spawn waiting for the ground there.
// 20 s: a client still busy (big add-on packs just loaded) took over 8 s for a heavy server s spawn
// terrain, and the dimension-transfer fallback then got the player kicked (flat, 2026-12-08).
const spawnGroundWait = 20 * time.Second

// phase2Done: the client is in the new world. Put it at the spawn and unfreeze it.
//
// On a server that sends sub-chunks on request the ground at the spawn is not there yet: the
// client first gets the relay's own air for those columns (placeholders.go), and the server's
// blocks only after it asked for them. Unfrozen before that, the player fell through the spawn
// and kept falling, and the server followed them down: they were back in the void below the
// world with no health, for good (their position is saved). A server that had just started
// answers slowly enough for that. So the player stays frozen until the server's blocks for the
// spawn column have passed, or spawnGroundWait at most.
func (t *transfer) phase2Done(s *switchSession) {
	s.sendClient(&packet.StopSound{StopAll: true})
	s.sendClient(s.position(t.spawn, t.rot))
	s.mu.Lock()
	s.armSettle(t.l, t.spawn, false) // kept for a fallback, never sent twice: see dimreplay.go
	s.mu.Unlock()
	s.forwardMu.Lock()
	s.flushMoveQueue(t)
	s.forwardMu.Unlock()
	t.releaseAtSpawn(s)
	t.tryFinalize(s)
}

// releaseAtSpawn unfreezes the player at the spawn: at once, or once the ground there arrived (see
// phase2Done).
func (t *transfer) releaseAtSpawn(s *switchSession) {
	unfreeze := func() {
		s.sendClient(s.flags(map[uint32]bool{protocol.EntityDataFlagBreathing: true, protocol.EntityDataFlagHasGravity: true}))
		s.sendClient(&packet.UpdateClientInputLocks{})
	}
	t.mu.Lock()
	ground := t.ground
	t.mu.Unlock()
	if ground == nil {
		unfreeze()
		return
	}
	go func() {
		defer s.recoverSession("spawn wait")
		start := time.Now()
		timedOut := false
		select {
		case <-ground:
		case <-time.After(spawnGroundWait):
			timedOut = true
		case <-s.ctx.Done():
			return
		}
		s.mu.Lock()
		still := s.cur == t.l && s.hold == nil
		s.mu.Unlock()
		if !still {
			return // moved on to another server meanwhile (that move unfreezes), or held again
		}
		if waited := time.Since(start); timedOut || waited > time.Second {
			s.log.Info("network: waited for the ground at the spawn", "server", t.l.server.Name, "waited", waited.Round(time.Millisecond), "timedOut", timedOut)
		}
		s.sendClient(s.position(t.spawn, t.rot))
		unfreeze()
	}()
}

func (t *transfer) onPlayStatus(s *switchSession) {
	t.mu.Lock()
	if t.playStatus {
		t.mu.Unlock()
		return
	}
	t.playStatus = true
	t.mu.Unlock()
	// Tell the server now, not once the client is out of its loading screen (as WaterdogPE does):
	// Dragonfly only puts the player in the world and sends chunks after this, and the client only
	// leaves the loading screen once it has chunks. Waiting deadlocked until Dragonfly gave up.
	if t.screenless() || t.reattach {
		_ = t.l.c.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeEnd})
	}
	_ = t.l.c.WritePacket(&packet.SetLocalPlayerAsInitialised{EntityRuntimeID: t.l.startGame.EntityRuntimeID})
	if t.seamless {
		close(t.spawnReady)
	}
	t.tryFinalize(s)
}

// tryFinalize ends the move once both the dimension changes are done and the server spawned the
// player: the server is told the player is initialised.
func (t *transfer) tryFinalize(s *switchSession) {
	t.mu.Lock()
	if t.finalized || !t.playStatus || t.phase != 0 || (t.screenless() && !t.released.Load()) {
		t.mu.Unlock()
		return
	}
	t.finalized = true
	if t.timer != nil {
		t.timer.Stop()
	}
	t.mu.Unlock()
	s.mu.Lock()
	if s.transfer == t {
		s.transfer = nil
	}
	if t.reattach && strings.EqualFold(s.lastHold.server, t.l.server.Name) {
		s.lastHold.settled = true // see holdDeadline
	}
	s.mu.Unlock()
	time.AfterFunc(5*time.Second, func() {
		defer s.recoverSession("sub-chunk log")
		s.mu.Lock()
		n, kept := s.subServed, len(s.columns)
		s.subServed = 0
		s.mu.Unlock()
		if n > 0 {
			s.log.Info("network: sub-chunk requests answered from the server's whole columns", "server", t.l.server.Name, "requests", n, "columnsKept", kept)
		}
	})
	if t.reattach {
		s.log.Info("network: held player back on their server", "server", t.l.server.Name, "serverAnswered", t.answered.Round(time.Millisecond),
			"held", t.held.Round(time.Millisecond), "total", time.Since(t.start).Round(time.Millisecond))
		return
	}
	s.log.Info("network: move finished", "server", t.l.server.Name, "serverAnswered", t.answered.Round(time.Millisecond),
		"leftOldWorld", t.phase1.Round(time.Millisecond), "inNewWorld", t.phase2.Round(time.Millisecond),
		"total", time.Since(t.start).Round(time.Millisecond))
	if h := pluginHooks(); h != nil {
		h.Switched(s.playerInfo(), t.from)
	}
}

// fail gives up on a move that already took the player off their old server: there is nothing to go
// back to, so the player is disconnected.
func (t *transfer) fail(s *switchSession, reason string) {
	t.mu.Lock()
	if t.finalized {
		t.mu.Unlock()
		return
	}
	t.finalized = true
	phase, ps := t.phase, t.playStatus
	t.mu.Unlock()
	s.log.Warn("network: move failed midway", "server", t.l.server.Name, "reason", reason,
		"phase", phase, "serverSpawned", ps, "after", time.Since(t.start).Round(time.Millisecond))
	if t.reattach {
		t.l.close() // backendGone holds the player again with the time left, or moves them on
		return
	}
	t.l.close()
	s.disconnect(fmt.Sprintf("Could not move you to %s: %s", t.l.server.Name, reason))
}

const (
	inputLockCamera   = 1 << 1
	inputLockMovement = 1 << 2
)

var _ = uuid.Nil

const (
	// actorEventRespawn finishes a respawn on the client (ActorEvent 18).
	actorEventRespawn = 18
)

func (t *transfer) inPhase2() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.phase == 2
}

// kickReason shows the player why their server let them go. A server's message can be just a
// translation key, such as %disconnect.disconnected (the Dragonfly shutdown message). Clients only
// translate keys in a translation text, so a key is sent as one instead of as raw chat.
func (s *switchSession) kickReason(reason string) {
	if key, ok := translationKey(reason); ok {
		if s.reply != nil {
			s.message("<red>%s</red>", keyFallback(key))
			return
		}
		s.sendClient(&packet.Text{TextType: packet.TextTypeTranslation, NeedsTranslation: true, Message: "%" + key})
		return
	}
	s.message("<red>%s</red>", reason)
}

// translationKey reports the key of a reason that is only a translation key, such as
// "%disconnect.disconnected".
func translationKey(reason string) (string, bool) {
	r := strings.TrimSpace(text.Clean(reason))
	if len(r) < 2 || r[0] != '%' {
		return "", false
	}
	key := r[1:]
	for _, c := range key {
		if !(c == '.' || c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return "", false
		}
	}
	return key, strings.Contains(key, ".")
}

// keyFallback is the English text of a key, where no client translates it.
func keyFallback(key string) string {
	switch key {
	case "disconnect.disconnected":
		return "Disconnected by Server"
	case "disconnect.timeout":
		return "Timed out"
	case "disconnect.kicked":
		return "You were kicked"
	}
	return "Disconnected"
}
