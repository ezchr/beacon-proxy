package plugin

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

// Inspecting players: for plugins that check how players play, like an anticheat. They see each
// login before it is let in and then everything that passes between the player and their server.
// Needs the permission "inspect".

// LoginDetails is a login that passed the Xbox check, before Beacon decided anything about it.
type LoginDetails struct {
	Player *Player `json:"player"`
	// PlayFabID is the one in the signed token; ClientData has the one the client claims.
	PlayFabID string `json:"playfab_id"`
	TitleID   string `json:"title_id"`
	// ClientData is what the client says about itself: device, skin, settings.
	ClientData login.ClientData `json:"client_data"`
	// Login is the whole Login packet, header included; empty for a split-screen player.
	Login []byte `json:"login"`
	// WorldJoin is a join from the Friends tab or an invite, not by address.
	WorldJoin bool `json:"world_join"`
	// JoinHost is the host the client asked for when it joined by address, empty if not known.
	JoinHost string `json:"join_host"`
	// Nonce is "ok" or "wrong" for a world join: whether the world gave this player the nonce in
	// ClientData. Empty when Beacon does not check.
	Nonce string `json:"nonce"`
	// Datacenter: the address is on Beacon's datacenter list.
	Datacenter bool `json:"datacenter"`
}

// LoginCheckEvent is a login to look at.
type LoginCheckEvent struct {
	LoginDetails
	refusal
}

func (e *LoginCheckEvent) bind(b *Beacon) { bindPlayer(&e.Player, b) }

func bindPlayer(p **Player, b *Beacon) {
	if *p == nil {
		*p = &Player{}
	}
	(*p).b = b
}

// OnLoginCheck is called for every login before Beacon's own checks (bans, closed network) and
// OnLogin. It may refuse the player with e.Deny.
func (b *Beacon) OnLoginCheck(f func(e *LoginCheckEvent)) {
	listen(b, "login_check", f, func(e *LoginCheckEvent) any {
		if e.denied {
			return e.no()
		}
		return none{}
	})
}

// OnLoginRefused is called when Beacon refuses a login that OnLoginCheck let through.
func (b *Beacon) OnLoginRefused(f func(p *Player, reason string)) {
	type event struct {
		PlayerEvent
		Reason string `json:"reason"`
	}
	listen(b, "login_refused", func(e *event) { f(e.Player, e.Reason) }, nil)
}

// InspectedPlayer is a player whose inspection starts, once they are in the game.
type InspectedPlayer struct {
	LoginDetails
	// Offer is the WebRTC offer their game connected with, if it did.
	Offer string `json:"offer"`
	// RuntimeID and UniqueID are the player's own entity, as their game numbers it.
	RuntimeID uint64 `json:"runtime_id"`
	UniqueID  int64  `json:"unique_id"`
	// FirstPacket is the id of the first packet after the login, CacheStatus the client cache
	// setting the game sent; nil when not seen.
	FirstPacket *uint32 `json:"first_packet"`
	CacheStatus *bool   `json:"cache_status"`
	// Resumed: they were already playing when the plugin started. State then holds the latest
	// packets (header included) that set their own game mode, abilities, speed and effects. What
	// they were shown before, such as other players, is not known.
	Resumed bool     `json:"resumed"`
	State   [][]byte `json:"state"`
	// Server is the server they are on and StartGame its StartGame packet, without header.
	Server    string `json:"on_server"`
	StartGame []byte `json:"start_game"`
}

// Batch is what a server sent the player in one go.
type Batch struct {
	Server string
	// Mark follows the batch: the player's game sends it back once it has handled the batch and
	// everything before it (Inspector.Answered).
	Mark int64
	// Packets are the ones asked for, header included. There may be none.
	Packets [][]byte
}

// Inspector is what a plugin does with one player's packets. The functions of one player run one
// after the other, in the order things happened; those of different players run side by side.
// Those left out are skipped. Packets have the numbers of the player's own game.
type Inspector struct {
	// Client is a packet the player sent; false keeps it from their server.
	Client func(id uint32, payload []byte) bool
	// Batch is told, not asked: the packets are on their way to the player.
	Batch func(Batch)
	// Answered is the game's answer to a mark, which is the mark times 1,000,000 (on PlayStation
	// times 1,000). Compare it with the marks of the batches: it answers that one and all before.
	Answered func(answer int64)
	// Server is the player arriving on another server. What the old one showed them is gone.
	Server func(name string, startGame []byte)
	// BadPacket is a packet Beacon dropped because a server could not have read it.
	BadPacket func(what string)
	// Close is the player leaving.
	Close func()
}

// Inspect describes what to inspect.
type Inspect struct {
	// FromClient and FromServer are the packet ids wanted.
	FromClient, FromServer []uint32
	// Start is called for each player; nil leaves the player alone.
	Start func(p *InspectedPlayer) *Inspector
	// WatchOnly: Inspector.Client's answers don't count, and packets don't wait for them. It can be
	// changed with SetWatchOnly.
	WatchOnly bool
}

// Inspection is a running Inspect.
type Inspection struct {
	c   net.Conn
	wmu sync.Mutex
}

// Inspect starts inspecting players, those already online too. A plugin does it once.
//
// Batches never wait for the plugin. A packet of the player's waits for Inspector.Client, a quarter
// of a second at most: keep it fast.
func (b *Beacon) Inspect(what Inspect) (*Inspection, error) {
	if what.Start == nil {
		return nil, errors.New("inspect: Start is missing")
	}
	c, err := net.DialTimeout("tcp", b.addr, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("inspect: %w", err)
	}
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "inspect.open", "params": args{
		"secret": b.secret, "client": what.FromClient, "server": what.FromServer, "ask": !what.WatchOnly}})
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReaderSize(c, 256<<10)
	var m message
	if _, err = c.Write(append(line, '\n')); err == nil {
		if line, err = r.ReadBytes('\n'); err == nil {
			err = json.Unmarshal(line, &m)
		}
	}
	if err == nil && m.Error != nil {
		err = m.Error
	}
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("inspect: %w", err)
	}
	_ = c.SetDeadline(time.Time{})
	in := &Inspection{c: c}
	go func() {
		<-b.Context.Done()
		_ = c.Close()
	}()
	go func() {
		defer b.stop() // Beacon went away: it starts the plugin again
		in.read(b, r, what.Start)
	}()
	return in, nil
}

// SetWatchOnly changes Inspect.WatchOnly.
func (in *Inspection) SetWatchOnly(on bool) error {
	ask := byte(1)
	if on {
		ask = 0
	}
	return in.send([]byte{2, 0, 0, 0, 3, ask})
}

func (in *Inspection) send(b []byte) error {
	in.wmu.Lock()
	defer in.wmu.Unlock()
	_, err := in.c.Write(b)
	return err
}

func (in *Inspection) read(b *Beacon, r *bufio.Reader, start func(*InspectedPlayer) *Inspector) {
	players := map[uint32]*inspected{}
	defer func() {
		for _, p := range players {
			p.push(nil)
		}
	}()
	head := make([]byte, 4)
	for {
		if _, err := io.ReadFull(r, head); err != nil {
			return
		}
		n := binary.LittleEndian.Uint32(head)
		if n < 5 || n > 64<<20 {
			b.Log.Error("bad inspect frame", "length", n)
			return
		}
		f := make([]byte, n)
		if _, err := io.ReadFull(r, f); err != nil {
			return
		}
		num := binary.LittleEndian.Uint32(f[1:])
		p := players[num]
		switch {
		case f[0] == 1:
			p = &inspected{in: in, b: b, num: num, more: make(chan struct{}, 1)}
			players[num] = p
			go p.run(start)
		case p == nil:
			continue
		}
		p.push(f)
		if f[0] == 7 {
			delete(players, num)
			p.push(nil)
		}
	}
}

// inspected is one player's queue: a slow player holds up nobody else.
type inspected struct {
	in  *Inspection
	b   *Beacon
	num uint32
	do  *Inspector

	mu    sync.Mutex
	queue [][]byte
	more  chan struct{}
}

func (p *inspected) push(f []byte) {
	p.mu.Lock()
	p.queue = append(p.queue, f)
	p.mu.Unlock()
	select {
	case p.more <- struct{}{}:
	default:
	}
}

func (p *inspected) run(start func(*InspectedPlayer) *Inspector) {
	for range p.more {
		p.mu.Lock()
		q := p.queue
		p.queue = nil
		p.mu.Unlock()
		for _, f := range q {
			if f == nil {
				return
			}
			p.handle(f, start)
		}
	}
}

func (p *inspected) handle(f []byte, start func(*InspectedPlayer) *Inspector) {
	kind, body := f[0], f[5:]
	keep, question := true, uint32(0)
	defer func() {
		if r := recover(); r != nil {
			p.b.Log.Error("the plugin panicked inspecting a player", "panic", fmt.Sprint(r))
		}
		if question != 0 {
			v := binary.LittleEndian.AppendUint32([]byte{6, 0, 0, 0, 1}, question)
			if keep {
				v = append(v, 1)
			} else {
				v = append(v, 0)
			}
			_ = p.in.send(v)
		}
	}()
	if kind == 1 {
		var who InspectedPlayer
		if err := json.Unmarshal(body, &who); err != nil {
			p.b.Log.Error("can't read an inspected player", "err", err)
		} else {
			bindPlayer(&who.Player, p.b)
			p.do = start(&who)
		}
		if p.do == nil {
			_ = p.in.send(binary.LittleEndian.AppendUint32([]byte{5, 0, 0, 0, 2}, p.num))
		}
		return
	}
	do := p.do
	if kind == 4 && len(body) >= 8 {
		question = binary.LittleEndian.Uint32(body)
	}
	if do == nil {
		return
	}
	switch kind {
	case 2:
		if do.Batch != nil {
			if batch, ok := readBatch(body); ok {
				do.Batch(batch)
			}
		}
	case 3:
		if do.Answered != nil && len(body) >= 8 {
			do.Answered(int64(binary.LittleEndian.Uint64(body)))
		}
	case 4:
		if do.Client != nil && len(body) >= 8 {
			keep = do.Client(binary.LittleEndian.Uint32(body[4:]), body[8:])
		}
	case 5:
		if name, rest, ok := cutBytes(body); ok && do.Server != nil {
			do.Server(string(name), rest)
		}
	case 6:
		if do.BadPacket != nil {
			do.BadPacket(string(body))
		}
	case 7:
		if do.Close != nil {
			do.Close()
		}
	}
}

func readBatch(b []byte) (out Batch, ok bool) {
	if len(b) < 8 {
		return out, false
	}
	out.Mark = int64(binary.LittleEndian.Uint64(b))
	name, b, ok := cutBytes(b[8:])
	if !ok {
		return out, false
	}
	out.Server = string(name)
	n, k := binary.Uvarint(b)
	if k <= 0 {
		return out, false
	}
	b = b[k:]
	for range n {
		var pk []byte
		if pk, b, ok = cutBytes(b); !ok {
			return out, false
		}
		out.Packets = append(out.Packets, pk)
	}
	return out, true
}

// cutBytes takes a length and that many bytes off b.
func cutBytes(b []byte) (head, rest []byte, ok bool) {
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)-k) {
		return nil, nil, false
	}
	return b[k : k+int(n)], b[k+int(n):], true
}
