package bridge

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

type seamlessWire struct {
	net.Conn
	mu          sync.Mutex
	in          chan []byte
	out         [][]byte
	outAt       []time.Time
	closed      chan struct{}
	once        sync.Once
	beforeWrite func()
}

func newSeamlessWire() *seamlessWire {
	return &seamlessWire{in: make(chan []byte, 32), closed: make(chan struct{})}
}
func (w *seamlessWire) ReadPacket() ([]byte, error) {
	select {
	case b := <-w.in:
		return b, nil
	case <-w.closed:
		return nil, net.ErrClosed
	}
}
func (w *seamlessWire) Write(b []byte) (int, error) {
	if w.beforeWrite != nil {
		w.beforeWrite()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out = append(w.out, bytes.Clone(b))
	w.outAt = append(w.outAt, time.Now())
	return len(b), nil
}
func (w *seamlessWire) Close() error { w.once.Do(func() { close(w.closed) }); return nil }
func (w *seamlessWire) feed(t *testing.T, pks ...packet.Packet) {
	t.Helper()
	var b bytes.Buffer
	raw := make([][]byte, len(pks))
	for i, pk := range pks {
		raw[i] = encodePacket(pk)
	}
	if err := packet.NewEncoder(&b).Encode(raw); err != nil {
		t.Fatal(err)
	}
	w.in <- bytes.Clone(b.Bytes())
}
func (w *seamlessWire) packets(t *testing.T) []packet.Packet {
	t.Helper()
	w.mu.Lock()
	frames := append([][]byte{}, w.out...)
	w.mu.Unlock()
	pool := packet.NewServerPool()
	for id, f := range packet.NewClientPool() {
		pool[id] = f
	}
	var result []packet.Packet
	for _, frame := range frames {
		raws, err := packet.NewDecoder(bytes.NewReader(frame)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range raws {
			id, payload, err := splitPacket(raw)
			if err != nil {
				t.Fatal(err)
			}
			pk := pool[id]()
			if err := decodeInto(pk, payload); err != nil {
				t.Fatal(err)
			}
			result = append(result, pk)
		}
	}
	return result
}

func seamlessFixture(t *testing.T, requestMode bool) (*switchSession, *link, *link, *seamlessWire, *seamlessWire) {
	t.Helper()
	before := seamlessSwitches.Load()
	SetSeamlessSwitches(true)
	t.Cleanup(func() { SetSeamlessSwitches(before) })
	s := testSession()
	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	s.n, s.log = &Network{}, slog.New(slog.NewTextHandler(io.Discard, nil))
	s.chunkRadius, s.proto = 4, protocol.CurrentProtocol
	s.pool = packet.NewServerPool()
	for id, f := range packet.NewClientPool() {
		s.pool[id] = f
	}
	var err error
	s.palette, err = newBlockPalette(nil)
	if err != nil {
		t.Fatal(err)
	}
	client, oldWire, destWire := newSeamlessWire(), newSeamlessWire(), newSeamlessWire()
	s.client = proxy.NewProxyConn(client, false)
	old := &link{server: ServerConfig{Name: "old"}, conn: oldWire, closed: make(chan struct{}), startGame: &packet.StartGame{Dimension: dimOverworld}}
	dest := &link{server: ServerConfig{Name: "new"}, conn: destWire, c: proxy.NewProxyConn(destWire, false), closed: make(chan struct{}),
		startGame: &packet.StartGame{EntityRuntimeID: 77, EntityUniqueID: 77, Dimension: dimOverworld, PlayerPosition: mgl32.Vec3{8, 65, 8}}}
	s.cur = old
	s.n.requestMode.Store("new", requestMode)
	t.Cleanup(func() {
		s.cancel(context.Canceled)
		dest.close()
		old.close()
		s.mu.Lock()
		if s.transfer != nil {
			s.transfer.mu.Lock()
			if s.transfer.timer != nil {
				s.transfer.timer.Stop()
			}
			s.transfer.mu.Unlock()
		}
		s.forgetColumns()
		s.mu.Unlock()
	})
	return s, old, dest, client, destWire
}

func waitSeamless(t *testing.T, f func() bool) {
	t.Helper()
	until := time.Now().Add(2 * time.Second)
	for time.Now().Before(until) {
		if f() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition did not complete")
}

func TestSeamlessTransferClearsEntitiesAndChunks(t *testing.T) {
	for _, requestMode := range []bool{false, true} {
		t.Run(map[bool]string{false: "whole-columns", true: "sub-chunks"}[requestMode], func(t *testing.T) {
			s, old, dest, client, backend := seamlessFixture(t, requestMode)
			otherPlayer := uuid.New()
			for _, pk := range []packet.Packet{
				&packet.AddActor{EntityRuntimeID: 50, EntityUniqueID: 50},
				&packet.AddItemActor{EntityRuntimeID: 51, EntityUniqueID: 51},
				&packet.AddPlayer{UUID: otherPlayer, EntityRuntimeID: 52, AbilityData: protocol.AbilityData{EntityUniqueID: 52}},
				&packet.PlayerList{Entries: []protocol.PlayerListEntry{{UUID: otherPlayer, ActionType: protocol.PlayerListActionAdd}}},
				&packet.SetActorLink{EntityLink: protocol.EntityLink{RiddenEntityUniqueID: 50, RiderEntityUniqueID: s.clientUID, Type: protocol.EntityLinkRider}},
				&packet.BossEvent{BossEntityUniqueID: 53, EventType: packet.BossEventShow},
				&packet.LevelChunk{Position: protocol.ChunkPos{0, 0}},
				&packet.LevelChunk{Position: protocol.ChunkPos{9, -4}},
			} {
				s.track(encodePacket(pk))
			}
			if !s.moveWithLink(dest, dest.server, time.Now(), 0) {
				t.Fatal("move refused")
			}
			select {
			case <-old.closed:
			default:
				t.Fatal("old link not closed")
			}
			var cleared = map[protocol.ChunkPos]bool{}
			removed := map[int64]bool{}
			unlink, hidden, list := false, false, false
			for _, pk := range client.packets(t) {
				switch pk := pk.(type) {
				case *packet.ChangeDimension:
					t.Fatal("same-dimension switch sent a ChangeDimension")
				case *packet.StartGame:
					t.Fatal("switch sent a second StartGame")
				case *packet.LevelChunk:
					if pk.SubChunkCount != 0 || pk.CacheEnabled || len(pk.RawPayload) != 49 {
						t.Fatal("old terrain not fully replaced")
					}
					cleared[pk.Position] = true
				case *packet.RemoveActor:
					removed[pk.EntityUniqueID] = true
				case *packet.SetActorLink:
					unlink = pk.EntityLink.Type == protocol.EntityLinkRemove
				case *packet.BossEvent:
					hidden = pk.EventType == packet.BossEventHide
				case *packet.PlayerList:
					list = len(pk.Entries) == 1 && pk.Entries[0].ActionType == protocol.PlayerListActionRemove
				}
			}
			if len(cleared) != 2 || !cleared[protocol.ChunkPos{0, 0}] || !cleared[protocol.ChunkPos{9, -4}] {
				t.Fatal("not every old column was cleared")
			}
			if len(removed) != 3 || !removed[50] || !removed[51] || !removed[52] || removed[s.clientUID] || !unlink || !hidden || !list {
				t.Fatalf("old entity state survived: removed=%v unlink=%t bossHidden=%t listRemoved=%t", removed, unlink, hidden, list)
			}
			if s.forward(old, [][]byte{encodePacket(&packet.AddActor{EntityRuntimeID: 99, EntityUniqueID: 99})}) {
				t.Fatal("old link could still send entities")
			}
			backend.feed(t, &packet.PlayStatus{Status: packet.PlayStatusPlayerSpawn})
			waitSeamless(t, func() bool {
				for _, pk := range backend.packets(t) {
					if _, ok := pk.(*packet.SetLocalPlayerAsInitialised); ok {
						return true
					}
				}
				return false
			})
			s.mu.Lock()
			tr := s.transfer
			s.mu.Unlock()
			if tr == nil || tr.released.Load() {
				t.Fatal("spawn released without destination terrain")
			}
			if requestMode {
				s.mu.Lock()
				feet := s.awaitFeet
				s.mu.Unlock()
				// A sky section far above the feet must not release the spawn (y 100).
				backend.feed(t, &packet.LevelChunk{Position: protocol.ChunkPos{0, 0}, SubChunkLimit: protocol.Option(int32(23))},
					&packet.SubChunk{Position: protocol.SubChunkPos{0, feet + 4, 0}, SubChunkEntries: []protocol.SubChunkEntry{{Result: protocol.SubChunkResultSuccessAllAir}}})
				time.Sleep(300 * time.Millisecond)
				if tr.released.Load() {
					t.Fatal("spawn released on an all-air sky section")
				}
				// The feet section all air plus the one below: the ground is there.
				backend.feed(t, &packet.SubChunk{Position: protocol.SubChunkPos{0, feet, 0}, SubChunkEntries: []protocol.SubChunkEntry{
					{Result: protocol.SubChunkResultSuccessAllAir}, {Offset: protocol.SubChunkOffset{0, -1, 0}, Result: protocol.SubChunkResultSuccessAllAir}}})
			} else {
				backend.feed(t, emptyChunk(0, 0, 0, false))
			}
			waitSeamless(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.transfer == nil })
			if !tr.released.Load() {
				t.Fatal("transfer ended without releasing input")
			}
			for _, pk := range client.packets(t) {
				if a, ok := pk.(*packet.AddActor); ok && a.EntityUniqueID == 99 {
					t.Fatal("late old entity reached client")
				}
			}
		})
	}
}

func TestSeamlessTracksDestinationSavedPosition(t *testing.T) {
	s, _, dest, _, backend := seamlessFixture(t, false)
	if !s.moveWithLink(dest, dest.server, time.Now(), 0) {
		t.Fatal("move refused")
	}
	backend.feed(t, emptyChunk(10, -3, 0, false), &packet.MovePlayer{EntityRuntimeID: 77, Position: mgl32.Vec3{168, 72, -40}}, &packet.PlayStatus{Status: packet.PlayStatusPlayerSpawn})
	waitSeamless(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.transfer == nil })
	if s.awaitCol != ([2]int32{10, -3}) {
		t.Fatal("waited for StartGame's position instead of the saved position")
	}
}

func TestSeamlessRollbackAndCompatibility(t *testing.T) {
	s, _, dest, client, _ := seamlessFixture(t, false)
	SetSeamlessSwitches(false)
	if s.canSwitchSeamlessly(dest.startGame) {
		t.Fatal("disabled switch still seamless")
	}
	SetSeamlessSwitches(true)
	dest.startGame.Dimension = dimNether
	if s.canSwitchSeamlessly(dest.startGame) {
		t.Fatal("real dimension change bypassed")
	}
	dest.startGame.Dimension = dimOverworld
	// Every column the client holds is kept, with no cap; the publisher radius prunes the ones the
	// client unloads, and columns for another dimension are never held by the client.
	for i := 0; i <= seamlessMaxColumns; i++ {
		s.rememberSwitchChunk(chunkHead{pos: protocol.ChunkPos{int32(i), 0}})
	}
	s.rememberSwitchChunk(chunkHead{pos: protocol.ChunkPos{0, 9}, dimension: dimNether})
	if len(s.switchChunks) != seamlessMaxColumns+1 || !s.canSwitchSeamlessly(dest.startGame) {
		t.Fatalf("held columns %d, want all %d", len(s.switchChunks), seamlessMaxColumns+1)
	}
	s.pruneSwitchChunks([2]int32{0, 0}, 10)
	if len(s.switchChunks) != 12 {
		t.Fatalf("after the publisher moved %d columns kept, want 12 (0..11)", len(s.switchChunks))
	}
	s.forgetSwitchChunks()
	dest.startGame.ServerAuthoritativeInventory = true
	if s.moveWithLink(dest, dest.server, time.Now(), 0) {
		t.Fatal("incompatible server accepted")
	}
	for _, pk := range client.packets(t) {
		if _, ok := pk.(*packet.LevelChunk); ok {
			t.Fatal("old terrain cleared before compatibility check")
		}
	}
}

func TestSeamlessMissingGroundFallsBack(t *testing.T) {
	s, _, dest, client, _ := seamlessFixture(t, true)
	if !s.moveWithLink(dest, dest.server, time.Now(), 0) {
		t.Fatal("move refused")
	}
	s.mu.Lock()
	tr := s.transfer
	s.mu.Unlock()
	tr.fallbackToDimensions(s)
	if tr.screenless() || !tr.inPhase1() || tr.released.Load() {
		t.Fatal("fallback did not enter the established transfer path")
	}
	found := false
	for _, pk := range client.packets(t) {
		if c, ok := pk.(*packet.ChangeDimension); ok && c.Dimension == dimNether {
			found = true
		}
	}
	if !found {
		t.Fatal("fallback did not send a real reset")
	}
}

func TestClearedColumnsUseDimensionHeight(t *testing.T) {
	for dim, sections := range map[int32]int{0: 24, 1: 8, 2: 16} {
		pk := clearedColumn([2]int32{-7, 9}, dim)
		if len(pk.RawPayload) != sections*2+1 || pk.RawPayload[len(pk.RawPayload)-1] != 0 {
			t.Fatal("invalid biome-only cleared column")
		}
	}
}

func TestSeamlessDisabledAndRealDimensionsKeepLegacyTransfers(t *testing.T) {
	for _, realDimension := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "real-dimension"}[realDimension], func(t *testing.T) {
			s, _, dest, client, backend := seamlessFixture(t, false)
			if realDimension {
				dest.startGame.Dimension = dimNether
			} else {
				SetSeamlessSwitches(false)
			}
			completed := make(chan bool, 1)
			go func() { completed <- s.moveWithLink(dest, dest.server, time.Now(), 0) }()
			select {
			case ok := <-completed:
				if !ok {
					t.Fatal("move refused")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("legacy move deadlocked")
			}
			s.mu.Lock()
			tr := s.transfer
			s.mu.Unlock()
			if tr == nil || tr.seamless {
				t.Fatal("legacy transfer not selected")
			}
			if !realDimension {
				tr.dimChangeDone(s)
			}
			tr.dimChangeDone(s)
			backend.feed(t, &packet.PlayStatus{Status: packet.PlayStatusPlayerSpawn})
			waitSeamless(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.transfer == nil })
			changes := 0
			for _, pk := range client.packets(t) {
				if _, ok := pk.(*packet.ChangeDimension); ok {
					changes++
				}
			}
			want := 2
			if realDimension {
				want = 1
			}
			if changes != want {
				t.Fatalf("dimension changes=%d want=%d", changes, want)
			}
		})
	}
}

func TestSeamlessResetWaitsForInflightOldPackets(t *testing.T) {
	s, old, dest, client, _ := seamlessFixture(t, false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	client.beforeWrite = func() { once.Do(func() { close(started); <-release }) }
	oldDone := make(chan bool, 1)
	go func() {
		oldDone <- s.forward(old, [][]byte{encodePacket(&packet.AddActor{EntityRuntimeID: 99, EntityUniqueID: 99})})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("old packet did not start writing")
	}
	moved := make(chan bool, 1)
	go func() { moved <- s.moveWithLink(dest, dest.server, time.Now(), 0) }()
	close(release)
	select {
	case ok := <-oldDone:
		if !ok {
			t.Fatal("inflight packet unexpectedly dropped")
		}
	case <-time.After(time.Second):
		t.Fatal("old forwarding deadlocked")
	}
	select {
	case ok := <-moved:
		if !ok {
			t.Fatal("move refused")
		}
	case <-time.After(time.Second):
		t.Fatal("world reset deadlocked")
	}
	added, removed := -1, -1
	for i, pk := range client.packets(t) {
		if a, ok := pk.(*packet.AddActor); ok && a.EntityUniqueID == 99 {
			added = i
		}
		if r, ok := pk.(*packet.RemoveActor); ok && r.EntityUniqueID == 99 {
			removed = i
		}
	}
	if added < 0 || removed <= added {
		t.Fatal("old actor survived the ordered reset")
	}
	before := len(client.packets(t))
	s.sendSubChunkReply(old, airSubChunks(&packet.SubChunkRequest{Offsets: []protocol.SubChunkOffset{{}}}))
	if len(client.packets(t)) != before {
		t.Fatal("old pending air reply reached the new world")
	}
}

// Bedrock combines overlapping fades by retaining the later end time. Exercise
// actual transfer packets against that timing rule, including a delayed spawn
// column, so a long initial hold or a completion fade cannot regress unnoticed.
func TestSeamlessFadeExpiresPromptlyAfterTerrain(t *testing.T) {
	s, _, dest, client, backend := seamlessFixture(t, false)
	if !s.moveWithLink(dest, dest.server, time.Now(), 0) {
		t.Fatal("move refused")
	}
	s.mu.Lock()
	tr := s.transfer
	s.mu.Unlock()
	backend.feed(t, &packet.PlayStatus{Status: packet.PlayStatusPlayerSpawn})
	time.Sleep(450 * time.Millisecond) // keep the destination column genuinely pending
	if tr.released.Load() {
		t.Fatal("input released before terrain")
	}
	backend.feed(t, emptyChunk(0, 0, 0, false))
	waitSeamless(t, func() bool { return tr.released.Load() })
	released := time.Now()
	fades := client.cameraFades(t)
	if len(fades) < 2 {
		t.Fatal("fade was not refreshed while terrain was pending")
	}
	for _, sent := range fades {
		timing, ok := sent.fade.TimeData.Value()
		if !ok {
			t.Fatal("fade has implicit timings")
		}
		total := timing.FadeInDuration + timing.WaitDuration + timing.FadeOutDuration
		if total < 0.5 {
			t.Fatalf("fade duration=%f; want at least Bedrock's minimum 0.5s", total)
		}
		if timing.WaitDuration == 0 {
			continue // the release's single fade out
		}
		if timing.WaitDuration <= float32(seamlessFadeRefresh.Seconds()) {
			t.Fatal("refresh would arrive after fading out began")
		}
	}
	// Each fade replaces the one before: only the last one decides when the screen clears.
	last := fades[len(fades)-1]
	if lt, _ := last.fade.TimeData.Value(); lt.WaitDuration != 0 || lt.FadeInDuration != 0 {
		t.Fatal("release did not end with one plain fade out")
	} else if end := last.at.Add(time.Duration(float64(lt.FadeOutDuration) * float64(time.Second))); end.Sub(released) > 550*time.Millisecond {
		t.Fatal("client would remain black too long after terrain was ready")
	}
	time.Sleep(3 * seamlessFadeRefresh)
	if got := len(client.cameraFades(t)); got != len(fades) {
		t.Fatalf("fade kept refreshing after release: %d -> %d", len(fades), got)
	}
}

type seamlessSentFade struct {
	fade protocol.CameraInstructionFade
	at   time.Time
}

func (w *seamlessWire) cameraFades(t *testing.T) []seamlessSentFade {
	t.Helper()
	w.mu.Lock()
	frames, times := append([][]byte{}, w.out...), append([]time.Time{}, w.outAt...)
	w.mu.Unlock()
	var result []seamlessSentFade
	for i, frame := range frames {
		pks, err := packet.NewDecoder(bytes.NewReader(frame)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range pks {
			id, payload, err := splitPacket(raw)
			if err != nil {
				t.Fatal(err)
			}
			if id != packet.IDCameraInstruction {
				continue
			}
			var pk packet.CameraInstruction
			if err := decodeInto(&pk, payload); err != nil {
				t.Fatal(err)
			}
			if fade, ok := pk.Fade.Value(); ok {
				result = append(result, seamlessSentFade{fade, times[i]})
			}
		}
	}
	return result
}

// Old-server chunks still in flight when a move starts must reach the client before the clear of
// their column, never after: written after it, an old high column (y 100) stayed above
// the new server's low request-mode column, which only replaces the sections the client asks for.
func TestSeamlessOldChunksNeverAfterClear(t *testing.T) {
	for i := 0; i < 40; i++ {
		s, old, dest, client, backend := seamlessFixture(t, true)
		high := &packet.LevelChunk{Position: protocol.ChunkPos{5, 5}, SubChunkCount: 3, RawPayload: emptyChunkData(dimOverworld)}
		s.track(encodePacket(high))
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if !s.forward(old, [][]byte{encodePacket(high)}) {
					return
				}
			}
		}()
		if !s.moveWithLink(dest, dest.server, time.Now(), 0) {
			t.Fatal("move refused")
		}
		close(stop)
		<-done
		backend.feed(t, &packet.LevelChunk{Position: protocol.ChunkPos{5, 5}, SubChunkLimit: protocol.Option(int32(2))})
		cleared, sawNew := false, false
		waitSeamless(t, func() bool {
			cleared, sawNew = false, false
			for _, pk := range client.packets(t) {
				lc, ok := pk.(*packet.LevelChunk)
				if !ok || lc.Position != (protocol.ChunkPos{5, 5}) {
					continue
				}
				switch {
				case lc.SubChunkCount == 3:
					if cleared {
						t.Fatal("old column written after its clear")
					}
				case lc.SubChunkCount == 0 && len(lc.RawPayload) == 49:
					cleared = true
				default:
					if _, req := lc.SubChunkLimit.Value(); req {
						if !cleared {
							t.Fatal("new column before the old one was cleared")
						}
						sawNew = true
					}
				}
			}
			return cleared && sawNew
		})
	}
}
