package bridge

import (
	"image/color"
	"math"
	"sync/atomic"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

var seamlessSwitches atomic.Bool

// SetSeamlessSwitches is reloadable. Transfers already running keep their chosen
// path; disabling it restores dimension-based transfers for the next /server.
func SetSeamlessSwitches(enabled bool) { seamlessSwitches.Store(enabled) }

// groundColumns is bounded by this; the columns the client holds (switchChunks) are not: they are
// exactly what the client was sent and still keeps, pruned as the server's view moves.
const seamlessMaxColumns = 4096

// Bedrock combines fades using the later end time: a new fade cannot shorten a
// hold already sent. Use the client's 0.5s minimum and refresh only while waiting.
const seamlessFadeRefresh = 200 * time.Millisecond

// rememberSwitchChunk records a column the client was sent by the current server, so a seamless
// move clears exactly the columns the client holds. A column for another dimension is not kept by
// the client (it drops chunks that are not for its dimension), so it needs no clear; during a
// dimension move the columns for the move's target count, as they arrive while the session still
// names the step dimension (the old build lost those, and their terrain was never cleared). Sub-chunks
// always arrive for a column whose head was sent first, so the head marks the column; the clear
// replaces every section of the column, whatever height the server filled.
func (s *switchSession) rememberSwitchChunk(h chunkHead) {
	if h.dimension != s.dimension && (s.transfer == nil || h.dimension != s.transfer.target) {
		return
	}
	s.rememberSwitchColumn([2]int32{h.pos[0], h.pos[1]})
}

func (s *switchSession) rememberSwitchColumn(key [2]int32) {
	if s.switchChunks == nil {
		s.switchChunks = map[[2]int32]struct{}{}
	}
	s.switchChunks[key] = struct{}{}
}

// pruneSwitchChunks forgets the columns the client unloads when the server's publisher radius moves
// away from them. One column of margin: a column on the edge is cleared rather than missed.
func (s *switchSession) pruneSwitchChunks(center [2]int32, radius int32) {
	r := int64(radius) + 1
	for c := range s.switchChunks {
		dx, dz := int64(c[0]-center[0]), int64(c[1]-center[1])
		if dx*dx+dz*dz > r*r {
			delete(s.switchChunks, c)
		}
	}
}

func (s *switchSession) forgetSwitchChunks() {
	s.switchChunks = nil
}

func (s *switchSession) canSwitchSeamlessly(sg *packet.StartGame) bool {
	return seamlessSwitches.Load() && s.cur != nil && s.dimension == sg.Dimension &&
		!s.dead && s.host == nil && len(s.guests) == 0 && len(s.ptGuests) == 0
}

func (t *transfer) screenless() bool { return t.seamless && !t.fallback.Load() }

// clearedColumn replaces all old block sections, including columns absent from
// the destination. Biome palettes contain plains; no blocks or cached blobs.
func clearedColumn(pos [2]int32, dim int32) *packet.LevelChunk {
	sections := 24
	if dim == dimNether {
		sections = 8
	} else if dim == dimEnd {
		sections = 16
	}
	data := make([]byte, sections*2+1)
	for i := 0; i < sections; i++ {
		data[2*i], data[2*i+1] = 1, 2
	}
	return &packet.LevelChunk{Position: protocol.ChunkPos{pos[0], pos[1]}, Dimension: dim, RawPayload: data}
}

func seamlessCameraClear() *packet.CameraInstruction {
	return &packet.CameraInstruction{Clear: protocol.Option(true), RemoveTarget: protocol.Option(true), DetachFromEntity: protocol.Option(true)}
}

// seamlessFadeOut replaces the held black with one short fade out: black at once, then clear.
func seamlessFadeOut() *packet.CameraInstruction {
	timing := protocol.CameraFadeTimeData{FadeOutDuration: 0.5} // Bedrock's minimum whole fade
	return &packet.CameraInstruction{Fade: protocol.Option(protocol.CameraInstructionFade{
		TimeData: protocol.Option(timing), Colour: protocol.Option(color.RGBA{A: 255}),
	})}
}

func seamlessFade() *packet.CameraInstruction {
	// Each refresh holds black for 1.5 s: refreshed every 200 ms, a client that gets packets in
	// bursts no longer starts fading out between two refreshes (the screen blinked). The release
	// sends seamlessFadeOut, so the long hold does not delay it.
	timing := protocol.CameraFadeTimeData{WaitDuration: 1.5, FadeOutDuration: 0.15}
	return &packet.CameraInstruction{Fade: protocol.Option(protocol.CameraInstructionFade{
		TimeData: protocol.Option(timing), Colour: protocol.Option(color.RGBA{A: 255}),
	})}
}

// moveSeamlesslyLocked starts with s.mu held and returns with it unlocked. All
// compatibility/palette checks and the new link's entity/item rewrite are ready.
func (s *switchSession) moveSeamlesslyLocked(l, old *link, server ServerConfig, start time.Time, answered time.Duration, held bool) bool {
	sg := l.startGame
	t := &transfer{from: nameOf(old), start: start, answered: answered, l: l, target: sg.Dimension,
		spawn: sg.PlayerPosition, rot: mgl32.Vec2{sg.Pitch, sg.Yaw}, wired: true,
		seamless: true, spawnReady: make(chan struct{}), groundColumns: map[[2]int32]bool{}}
	var clear []packet.Packet
	for pos := range s.switchChunks {
		clear = append(clear, clearedColumn(pos, s.dimension))
	}
	s.forgetSwitchChunks()
	s.transfer, s.cur = t, l
	s.forgetColumns()
	s.placeholders = nil
	s.settling.Store(false) // old input is gated until the new spawn/ground are ready
	s.subChunkMode = s.n.usesRequestMode(server.Name)
	t.ground = s.awaitSpawnColumnLocked(t.spawn)
	s.armSettle(l, t.spawn, false)
	injects := s.resetClientLocked(sg)
	s.mu.Unlock()

	old.close()
	if held {
		s.sendClient(holdTitleClear()...)
	}
	s.log.Info("network: moving player without a dimension screen", "from", nameOf(old), "to", server.Name, "columnsCleared", len(clear))
	s.setBackendPing(l)
	t.timer = time.AfterFunc(transferTimeout, func() {
		defer s.recoverSession("seamless timeout")
		t.fail(s, "timed out")
	})
	// The new backend is not read until every old-world reset has been written.
	// Clearing the old terrain later could overwrite the destination's chunks.
	s.sendClient(seamlessCameraClear(), seamlessFade(), &packet.ClientBoundCloseForm{})
	s.sendClient(injects...)
	s.sendClient(s.holdFreeze()...)
	for len(clear) > 0 {
		n := min(128, len(clear))
		s.sendClient(clear[:n]...)
		clear = clear[n:]
	}
	s.sendClient(&packet.StopSound{StopAll: true}, s.position(t.spawn, t.rot))
	if s.ctx.Err() != nil {
		t.abandon(s)
		l.close()
		return false
	}
	_ = l.c.WritePacket(&packet.ServerBoundLoadingScreen{Type: packet.LoadingScreenTypeStart})
	_ = l.c.WritePacket(&packet.RequestChunkRadius{ChunkRadius: s.chunkRadius, MaxChunkRadius: s.maxRadius})
	go s.readBackend(l, false)
	go t.finishSeamless(s)
	return true
}

func chunkAt(pos mgl32.Vec3) [2]int32 {
	return [2]int32{int32(math.Floor(float64(pos[0]))) >> 4, int32(math.Floor(float64(pos[2]))) >> 4}
}

// The destination may announce a different saved position after StartGame
// (notably Geyser). Follow it rather than teleporting back to the initial spawn.
func (s *switchSession) moveSeamlessSpawnLocked(t *transfer, pos mgl32.Vec3, rot mgl32.Vec2) {
	if t.released.Load() {
		return
	}
	t.spawn, t.rot = pos, rot
	col := chunkAt(pos)
	if col == s.awaitCol {
		s.awaitFeet = int32(math.Floor(float64(pos[1])-1.72)) >> 4
		return
	}
	if s.awaitGround != nil {
		close(s.awaitGround)
	} // wake a waiter to read the new channel
	t.ground = s.awaitSpawnColumnLocked(pos)
	if t.groundColumns[col] {
		close(s.awaitGround)
		s.awaitGround = nil
	}
	s.armSettle(t.l, pos, false)
}

func (s *switchSession) noteSeamlessGroundLocked(col [2]int32) {
	t := s.transfer
	if t == nil || !t.screenless() || t.released.Load() {
		return
	}
	if _, ok := t.groundColumns[col]; !ok && len(t.groundColumns) < seamlessMaxColumns {
		t.groundColumns[col] = false // staged; only ready after forward wrote the batch
	}
}

func (s *switchSession) wroteSeamlessGround(l *link) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.transfer
	if t == nil || t.l != l || !t.screenless() {
		return
	}
	for col := range t.groundColumns {
		t.groundColumns[col] = true
	}
	if s.awaitGround != nil && t.groundColumns[s.awaitCol] {
		close(s.awaitGround)
		s.awaitGround = nil
	}
}

func (t *transfer) finishSeamless(s *switchSession) {
	defer s.recoverSession("seamless spawn")
	ticker := time.NewTicker(seamlessFadeRefresh)
	defer ticker.Stop()
waitForSpawn:
	for {
		select {
		case <-t.spawnReady:
			break waitForSpawn
		case <-ticker.C:
			if !t.refreshSeamlessFade(s) {
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
	deadline := time.NewTimer(spawnGroundWait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		if s.cur != t.l || s.transfer != t || s.hold != nil || !t.screenless() {
			s.mu.Unlock()
			return
		}
		ground := t.ground
		s.mu.Unlock()
		select {
		case <-ground:
		case <-ticker.C:
			if !t.refreshSeamlessFade(s) {
				return
			}
			continue
		case <-deadline.C:
			t.fallbackToDimensions(s)
			return
		case <-s.ctx.Done():
			return
		}
		s.forwardMu.Lock()
		s.mu.Lock()
		if t.ground != ground {
			s.mu.Unlock()
			s.forwardMu.Unlock()
			continue
		}
		if s.cur != t.l || s.transfer != t || !t.screenless() {
			s.mu.Unlock()
			s.forwardMu.Unlock()
			return
		}
		pos, rot := t.spawn, t.rot
		s.mu.Unlock()
		s.sendClient(s.position(pos, rot),
			s.flags(map[uint32]bool{protocol.EntityDataFlagBreathing: true, protocol.EntityDataFlagHasGravity: true}),
			&packet.UpdateClientInputLocks{}, seamlessFadeOut())
		t.released.Store(true)
		s.forwardMu.Unlock()
		t.tryFinalize(s)
		return
	}
}

func (t *transfer) refreshSeamlessFade(s *switchSession) bool {
	s.forwardMu.Lock()
	defer s.forwardMu.Unlock()
	s.mu.Lock()
	if s.cur != t.l || s.transfer != t || s.hold != nil || !t.screenless() || t.released.Load() {
		s.mu.Unlock()
		return false
	}
	spawnReady, groundReady := false, false
	select {
	case <-t.spawnReady:
		spawnReady = true
	default:
	}
	select {
	case <-t.ground:
		groundReady = true
	default:
	}
	s.mu.Unlock()
	if !spawnReady || !groundReady {
		s.sendClient(seamlessFade())
	}
	return s.ctx.Err() == nil
}

// A client that never requests/receives its spawn terrain gets the established
// dimension path on the same backend connection, not an unfreeze over the void.
func (t *transfer) fallbackToDimensions(s *switchSession) {
	s.forwardMu.Lock()
	defer s.forwardMu.Unlock()
	s.mu.Lock()
	if s.transfer != t || s.cur != t.l {
		s.mu.Unlock()
		return
	}
	t.mu.Lock()
	if t.finalized {
		t.mu.Unlock()
		s.mu.Unlock()
		return
	}
	t.fallback.Store(true)
	t.phase, t.queueing, t.wired = 1, true, false
	// Re-send already received spawn columns after the dimension reset too.
	for _, kept := range s.settle.chunks {
		t.queue = append(t.queue, kept.chunk)
		t.queue = append(t.queue, kept.after...)
	}
	t.mu.Unlock()
	if s.awaitGround != nil {
		close(s.awaitGround)
		s.awaitGround = nil
	}
	s.forgetColumns()
	s.forgetSwitchChunks()
	dim := otherDimension(s.dimension, t.target)
	s.dimension = dim
	pos, rot := t.spawn, t.rot
	s.mu.Unlock()
	s.log.Warn("network: seamless spawn terrain did not arrive, using dimension transfer", "server", t.l.server.Name)
	s.sendClient(s.position(pos.Add(mgl32.Vec3{2000, 0, 2000}), rot))
	s.sendClient(s.dimensionChange(dim, pos, true, s.subChunkMode)...)
}
