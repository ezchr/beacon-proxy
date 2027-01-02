package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/google/uuid"
	"github.com/sandertv/go-raknet"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/text"
)

// switchSession is one player of a Network: their connection to the relay, which outlives every
// backend they are moved between.
type switchSession struct {
	refusedWhy string // why a moderator's last command was refused, for the staff log
	n          *Network
	cfg        Config
	log        *slog.Logger
	client     *proxy.ProxyConn
	conn       net.Conn
	id         login.IdentityData
	cd         login.ClientData
	worn       atomic.Pointer[protocol.Skin] // the skin they changed to in game (wornskin.go), nil: cd's
	proto      int32
	pool       packet.Pool

	ctx    context.Context
	cancel context.CancelCauseFunc
	// loginRequest is a split-screen guest's SubClientLogin request, for packet logging.
	loginRequest []byte
	// packGen is Network.packGenFor(packsFor) when this client logged in. packsFor is the
	// resource-packs = "on-join" server whose packs the client got at its join ("" for none):
	// moving to another on-join server takes a join again (packRejoin).
	packGen  uint64
	packsFor string
	// baseGen and onJoinGens are the network's shared pack generation and each on-join server's
	// (in packsFor) at this login: a change to one only matters on its own server (packsChanged).
	baseGen    uint64
	onJoinGens map[string]uint64
	// packKeys is the resource packs the client got at its login, uuid -> uuid_version as listed
	// (packsChanged). nil for a stand-in session.
	packKeys map[string]string
	// loginServer is the server whose StartGame the client got (set by join, before any move): the
	// only one that may leave chunks to the client to build (clientgen.go).
	loginServer string
	// reply takes messages in place of a client: the console's stand-in session (moderation.go).
	reply func(string)
	// limited marks a stand-in session (reply) as a moderator's (ModerateAs).
	limited bool
	// keepTags keeps the colour tags in what a stand-in session says (the Java proxy shows them).
	keepTags bool
	// pp, on a stand-in session (reply), is the plugin player it runs commands for, as that player
	// with their permissions (pluginplayers.go).
	pp *PluginPlayer
	// rejoining is set once the player is being sent to join again (record).
	rejoining atomic.Bool

	wmu       sync.Mutex // client writes
	writes    uint64     // of them, wmu held
	forwardMu sync.Mutex // backend forwarding and world resets must not overtake one another

	mu sync.Mutex
	// What the client was given at its join, fixed for the whole connection.
	clientRID uint64
	// insp is what plugins that inspect players see of this one (inspect.go); nil without plugins.
	insp *inspect
	// loginDetails is what the plugins were told about the login.
	loginDetails LoginDetails
	// java is who a local connection is for (inprocess.go: a plugin's player), nil for Bedrock players.
	java *LocalPlayer
	// joined is when the player was let in, and announced (plughooks.go) whether plugins were told.
	joined    time.Time
	announced bool
	// commandList is the last command list the player's server sent, as it sent it (s.mu): the
	// plugins' commands are put in again when they change (plughooks.go).
	commandList []byte
	// The session's start, for plugins that inspect it: the first packet after the login and the
	// client's ClientCacheStatus (packScreen).
	startSeen, cacheSeen, cacheOn bool
	startFirst                    uint32
	clientUID                     int64
	palette                       *blockPalette
	itemIDs                       map[string]int32 // the client's item numbering (the union's)
	// The backend the player is on and the one they are being moved to.
	cur      *link
	transfer *transfer
	switchMu sync.Mutex // one move at a time

	// Client state the relay has to undo on a move (as WaterdogPE's EntityTracker).
	dimension int32
	// Coordinates only; seamless switches must clear every remembered old column.
	switchChunks map[[2]int32]struct{} // columns the client holds from the current server
	settle       chunkSettle           // chunks around the spawn, sent again once the client settled (dimreplay.go)
	placeholders map[[2]int32]bool     // columns the relay's own request-mode chunks still fill (placeholders.go)
	// settling, settlePos, settleUntil: see settle.go.
	settling     atomic.Bool
	settlePos    mgl32.Vec3
	settleUntil  time.Time
	settleLogged int
	// awaitGround is closed when the server's sub-chunks for awaitCol, the spawn column of a move,
	// pass (transfer.phase2Done). Nil when nothing waits.
	awaitGround chan struct{}
	awaitCol    [2]int32
	// awaitFeet is the sub-chunk (section) index under the spawn feet; awaitSecs the sections of
	// awaitCol that arrived, true when they hold blocks. The spawn's ground counts as there only
	// once the feet section arrived and holds blocks, or it and the section below arrived (see
	// spawnGroundLocked): a high spawn (y 100) was released on an all-air sky section
	// that came first, and the player fell into the void until the real ground arrived.
	awaitFeet int32
	awaitSecs map[int32]bool
	// columns are the columns the player's server sent whole, subPending the sub-chunk requests
	// waiting for one, subServed how many requests were answered from them (subserve.go).
	columns    map[[2]int32]*servedColumn
	subPending map[[2]int32][]pendingSub
	subServed  int
	// colMode: columns the server sent that the relay can't answer from (request mode or cached,
	// subserve.go); subForward the requests serveLocked passes on to the server.
	colMode     map[[2]int32]uint8
	subForward  []pendingSub
	subw        subWatch
	chunkRadius int32
	maxRadius   uint8
	// packets counts the client's packets for the packet rate limit (limits.go); readClient only.
	packets packetMeter
	// scrub: not an admin of the relay, so command block and NPC commands are blanked on the way
	// to the client (opfilter.go).
	scrub bool
	// scrubbed counts the packets with something to blank, by packet name.
	scrubbed     map[string]int
	subChunkMode bool
	entities     map[int64]bool
	players      map[uuid.UUID]bool
	bossBars     map[int64]bool
	waypoints    map[uuid.UUID]bool // locator bar waypoints the current server added
	objectives   map[string]bool
	scores       map[int64]protocol.ScoreboardEntry
	links        map[int64]int64
	containers   map[byte]byte
	fog          bool
	inputLocks   uint32
	hiddenHud    map[int32]bool
	dead         bool
	proxyRespawn bool

	// hold is set while the player waits on Beacon for their server to come back (hold.go);
	// lastHold is the last hold that ended with them back on it.
	hold     *holdState
	lastHold endedHold

	// Split-screen (subclient_guest.go). guests are a host's split-screen players by sub-client id;
	// a guest has its host, its sub-client id, inbox (its packets from the host's reader), guestLogin
	// (a Login made from its SubClientLogin) and derivedID (it plays as an identity made from the host's).
	guests map[byte]*switchSession
	// In passthrough mode (subclient_passthrough.go): ptGuests is the link each guest logged in on,
	// ptItems the guests that got their item list, ptUnion the union the client joined with.
	ptGuests map[byte]*link
	ptItems  map[byte]bool
	ptIDs    map[byte]login.IdentityData
	ptLogins map[byte][]byte // each passed-through guest's SubClientLogin, to log in again after a move
	// subRequest is a guest's login request (its SubClientLogin), startServer the server it joins.
	subRequest  []byte
	startServer string
	ptUnion     *union
	host        *switchSession
	sub         byte
	derivedID   bool
	inbox       chan []byte
	guestLogin  []byte
}

// link is the relay's connection to one backend for one player.
type link struct {
	server    ServerConfig
	c         *proxy.ProxyConn
	conn      backendConn
	startGame *packet.StartGame
	// pre is what the server sent between the login and StartGame other than the handshake
	// itself (Dragonfly sends VoxelShapes and JigsawStructureData there). A client joining needs
	// them: without the structure data it fails with "missing structure data" (error 148).
	pre [][]byte
	// itemReg is the server's item list when it came before StartGame (Geyser sends it there,
	// Dragonfly after): the item renumbering is built from it once the rewriter exists.
	itemReg *packet.ItemRegistry
	started chan struct{} // closed once StartGame arrived
	spawned bool
	// op: the server says the player is an operator on it, so they get its command blocks and NPCs
	// as they are (opfilter.go). Only the goroutine that reads the link touches it.
	op        bool
	rw        *rewriter
	closed    chan struct{}
	closeOnce sync.Once
	err       error // why the backend ended the link
}

func (l *link) close() {
	l.closeOnce.Do(func() {
		close(l.closed)
		_ = l.conn.Close()
	})
}

// HandleNetworkConn is HandleConn for a relay with a Network: the player can be moved between the
// network's servers without leaving.
func HandleNetworkConn(ctx context.Context, conn *nethernet.Conn, cfg Config) {
	handleNetwork(ctx, conn, true, cfg)
}

func handleNetwork(ctx context.Context, conn backendConn, isNetherNet bool, cfg Config) {
	n := cfg.Network
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	defer conn.Close()
	// One address's connections that have not logged in yet are capped (sessions-per-ip) before
	// anything is read from them.
	releasePending, ok := holdPending(conn.RemoteAddr())
	if !ok {
		refusePending(log, conn)
		return
	}
	defer releasePending()
	switch conn.(type) {
	case *nethernet.Conn, *raknet.Conn: // a game itself, not a plugin's player
		var handed bool
		if conn, handed = handOver(ctx, conn, cfg, releasePending, log); handed {
			return
		}
	}
	client := proxy.NewProxyConn(conn, isNetherNet)
	client.SetAuthEnabled(true)
	client.SetClientEncryption(!cfg.DisableClientEncryption)
	client.SetSkipEncryptionOnSecureTransport(!cfg.NetherNetEncryption)
	loginErr := client.ReadLoop()
	releasePending()
	if err := loginErr; err != nil {
		logRefusedLogin(log, client, conn.RemoteAddr().String(), err)
		_ = client.WritePacket(&packet.Disconnect{Message: "Error: " + err.Error()})
		time.Sleep(time.Second)
		return
	}
	id := client.IdentityData()
	if id.XUID == "" {
		log.Warn("client finished login without an authenticated identity - dropping it")
		return
	}
	if cfg.AllowXUID != nil && !cfg.AllowXUID(id.XUID) {
		log.Warn("rejected connection from disallowed xuid", "xuid", id.XUID, "displayName", id.DisplayName)
		_ = client.WritePacket(&packet.Disconnect{Message: "You are not allowed to join this server."})
		time.Sleep(time.Second)
		return
	}
	baseLog := log // without the player: for what outlives this session (the skin uploader)
	log = log.With("player", id.DisplayName)
	log.Info("player authenticated via xbox live", "xuid", id.XUID, "serverAddress", client.ClientData().ServerAddress)
	logLoginSize(log, client.RawLoginPacket(), client.ClientData())
	java := javaPlayerOf(conn) // a local player (inprocess.go)
	// Who gets the checks on Bedrock players, and by which address: a game that connected here
	// itself, now or before a plugin translated it (otherversions.go).
	bedrock, remote := java == nil, conn.RemoteAddr()
	if java != nil && java.Origin != nil {
		o := java.Origin
		bedrock, remote = true, o.addr
		cfg.World, cfg.WorldPlayers, cfg.CheckNonce, cfg.DirectIP = o.door.World, o.door.WorldPlayers, o.door.CheckNonce, o.door.DirectIP
	}
	// Plugins look at every login first, other plugins' players included.
	details := newLoginDetails(n, cfg, id, client.ClientData(), client.RawLoginPacket(), client.Protocol(), conn, java)
	if msg, refused := checkLogin(details); refused {
		log.Info("join refused by a plugin's login check", "message", msg)
		refuseClient(client, msg)
		return
	}
	if bedrock && !worldNonceOK(cfg, id.XUID, id.DisplayName, client.ClientData(), remote.String(), log) {
		loginRefused(details, "world nonce refused")
		_ = client.WritePacket(&packet.Disconnect{Message: nonceRefusal})
		time.Sleep(time.Second)
		return
	}
	if bedrock && !libraryLoginOK(id, client.ClientData(), remote, !cfg.DirectIP, log) {
		loginRefused(details, "a client library's default login")
		_ = client.WritePacket(&packet.Disconnect{Message: libraryRefusal})
		time.Sleep(time.Second)
		return
	}

	if msg, closed := Closed(); closed && !n.isStaff(id.XUID, id.DisplayName) {
		log.Info("join refused: the network is closed")
		_ = client.WritePacket(&packet.Disconnect{Message: msg})
		time.Sleep(time.Second)
		return
	}
	{
		ip := ""
		if _, _, addr, _ := dcVerdict(remote); addr != nil {
			ip = addr.String()
		}
		if msg, banned := n.refuseLogin(id.XUID, id.DisplayName, ip); banned && !(java != nil && java.JavaProxied) {
			log.Info("join refused: banned", "xuid", id.XUID)
			_ = client.WritePacket(&packet.Disconnect{Message: msg})
			time.Sleep(time.Second)
			return
		}
	}
	if blocked, verdict, ip, kind := dcVerdict(remote); bedrock {
		cd := client.ClientData()
		logJoin(fmt.Sprintf("%s bedrock name=%s xuid=%s ip=%s route=%s device=%d version=%s title=%s %s",
			time.Now().UTC().Format(time.RFC3339), id.DisplayName, id.XUID, ip, kind, int(cd.DeviceOS), cd.GameVersion, id.TitleID, verdict))
		if blocked && dcAllowedXUID(id.XUID) {
			log.Info("datacenter join let through: XUID on the allow list", "ip", ip, "verdict", verdict)
			blocked = false
		}
		if blocked {
			log.Warn("datacenter join turned away", "ip", ip, "verdict", verdict)
			loginRefused(details, "datacenter address")
			_ = client.WritePacket(&packet.Disconnect{Message: dcBlockMessage})
			time.Sleep(time.Second)
			return
		}
	}
	if _, _, ip, _ := dcVerdict(remote); ip != nil && bedrock && loginTooSoon(ip.String()) {
		log.Info("join refused: login rate limit", "ip", ip)
		_ = client.WritePacket(&packet.Disconnect{Message: loginTooFastMessage})
		time.Sleep(time.Second)
		return
	}
	if _, _, ip, _ := dcVerdict(remote); ip != nil && bedrock {
		release, ok := holdSession(ip.String(), id.XUID)
		if !ok {
			log.Info("join refused: sessions per IP", "ip", ip)
			_ = client.WritePacket(&packet.Disconnect{Message: tooManySessionsMessage})
			time.Sleep(time.Second)
			return
		}
		defer release()
	}
	if h := pluginHooks(); h != nil {
		if msg, refused := h.Login(loginInfo(n, cfg, client, id, conn, java)); refused {
			log.Info("join refused by a plugin", "message", msg)
			_ = client.WritePacket(&packet.Disconnect{Message: msg})
			time.Sleep(time.Second)
			return
		}
	}
	// The network's player count (onlinecount.go), and the cap (max-players, playercap.go).
	if !takeSlot(n.IsAdmin(id.XUID, id.DisplayName)) {
		log.Info("join refused: full", "cap", playerCap.Load())
		_ = client.WritePacket(&packet.Disconnect{Message: fullMessage})
		time.Sleep(time.Second)
		return
	}
	if countedByJavaProxy(java) {
		noteBedrock(-1)
	} else {
		defer noteBedrock(-1)
	}
	if cfg.WorldPlayers != nil {
		cfg.WorldPlayers.Add(1)
		defer cfg.WorldPlayers.Add(-1)
	}
	// The servers only get the relay's re-signed login, which GeyserMC's skin API refuses.
	uploadSkin(client.RawLoginPacket(), baseLog)
	if lr, ok := conn.(latencyReporter); ok {
		entry := registerPing(id.XUID, lr)
		defer unregisterPing(id.XUID, entry)
	}

	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cd := client.ClientData()
	cd.ThirdPartyName = id.DisplayName
	if cd.PlayFabID == "" {
		// 1.26.60 clients no longer put their PlayFab ID in the client data, only in the signed token, and
		// the servers do not get the token: without it other 1.26.60 clients cannot build a persona skin.
		cd.PlayFabID = strings.ToLower(id.PlayFabID)
	}
	s := &switchSession{
		packGen: n.packGen.Load(),
		n:       n, cfg: cfg, log: log, client: client, conn: conn, id: id, cd: cd, proto: client.Protocol(),
		pool: client.Pool(), ctx: sctx, cancel: cancel,
		chunkRadius: 16, maxRadius: 16, loginDetails: details,
		entities: map[int64]bool{}, players: map[uuid.UUID]bool{}, bossBars: map[int64]bool{}, waypoints: map[uuid.UUID]bool{},
		objectives: map[string]bool{}, scores: map[int64]protocol.ScoreboardEntry{}, links: map[int64]int64{},
		containers: map[byte]byte{}, hiddenHud: map[int32]bool{}, java: java,
	}
	s.scrub = !s.isAdmin()
	if old, ok := n.sessions.Swap(id.XUID, s); ok {
		old.(*switchSession).disconnect("You joined again from somewhere else.")
	}
	defer n.sessions.CompareAndDelete(id.XUID, s)

	if err := s.join(); err != nil {
		log.Warn("network: join failed", "err", err)
		s.disconnect("Could not join: " + err.Error())
		time.Sleep(time.Second)
		return
	}
	if cfg.OnJoin != nil {
		cfg.OnJoin(id.XUID, id.DisplayName)
	}
	s.announceJoin()
	defer s.announceLeave()
	in := startInspection(s)
	s.mu.Lock()
	s.insp = in
	s.mu.Unlock()
	go s.readClient()
	<-sctx.Done()
	if cause := context.Cause(sctx); cause != nil && !errors.Is(cause, context.Canceled) {
		log.Info("relay ended", "reason", cause)
	}
	s.mu.Lock()
	cur := s.cur
	s.mu.Unlock()
	if cur != nil {
		cur.close()
	}
	s.ptForgetAll()
	s.insp.end()
}

func (s *switchSession) serverName() string {
	if s.pp != nil {
		if p, ok := pluginPlayer(s.pp.XUID); ok {
			return p.Server
		}
		return s.pp.Server
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return ""
	}
	return s.cur.server.Name
}

var errClientBehind = errors.New("too much unsent data")

func (s *switchSession) writeClient(pks ...[]byte) error {
	if s.host != nil { // a split-screen player: the host's connection, addressed to their sub-client
		out := make([][]byte, len(pks))
		for i, raw := range pks {
			out[i] = subClientHeader(raw, s.sub)
		}
		return s.host.writeClient(out...)
	}
	s.debugSent("to-client", pks)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.writes++; s.writes%64 == 0 {
		if n := unsent(s.conn); n > maxClientQueue {
			go s.cancel(fmt.Errorf("the client does not keep up: %d MB not sent yet", n>>20))
			abortLogin(s.conn)
			return errClientBehind
		}
	}
	return s.client.WritePackets(pks)
}

func (s *switchSession) sendClient(pks ...packet.Packet) {
	raws := make([][]byte, 0, len(pks))
	for _, pk := range pks {
		raws = append(raws, encodePacket(pk))
	}
	if err := s.writeClient(raws...); err != nil {
		s.cancel(fmt.Errorf("write to client: %w", err))
	}
}

// record keeps what a server sent at a join or move (Network.record). A pack list showing packs
// this client did not get at its login (packsChanged: packs only download at a join) sends it to
// join again, once, to download them, landing back on server. That is checked once any download
// of the new packs is done, so the join again gets them. Other changes keep it relayed (items are
// renumbered per server, and new entities come with new packs).
func (s *switchSession) record(server string, id uint32, payload []byte) {
	s.n.record(server, id, payload)
	if id != packet.IDResourcePacksInfo || s.rejoining.Load() {
		return
	}
	go func() {
		defer s.recoverSession("record")
		s.n.refreshIfOld(server, 10*time.Second)
		s.n.waitFetch(server, 30*time.Second)
		if s.ctx.Err() != nil || !s.packsChanged(server) || !s.rejoining.CompareAndSwap(false, true) {
			return
		}
		s.log.Info("network: server has new resource packs, the player joins again to download them", "server", server)
		s.n.rememberRejoin(s.id.XUID, server)
		s.rejoin("The server just updated.\nJoin again to play.", 3*time.Second)
	}()
}

// packRejoin sends the player to join again to go to server, a resource-packs = "on-join" server
// whose packs their client did not get: packs only download at a join. They land on server
// (rememberRejoin), with its packs. A split-screen player can't join again alone: the host can.
// wait is how long the client has to show the message (or finish loading) before its transfer.
func (s *switchSession) packRejoin(server ServerConfig, wait time.Duration) {
	name := server.Name
	if name != "" {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	if s.host != nil {
		s.message("<red>%s needs its resource pack: the main player has to go there first.</red>", name)
		return
	}
	if !s.rejoining.CompareAndSwap(false, true) {
		return
	}
	s.log.Info("network: server's resource packs are given on joining it, the player joins again to download them", "server", server.Name, "has", s.packsFor)
	s.n.rememberRejoin(s.id.XUID, server.Name)
	s.message("<yellow>Downloading %s's resource pack...</yellow>", name)
	go s.rejoin(fmt.Sprintf("Join again to download %s's resource pack.", name), wait)
}

// rejoin transfers the client to the network again (Network.RejoinAddress) after wait, or asks the
// player to join again (msg) when there is no address or the client stays.
func (s *switchSession) rejoin(msg string, wait time.Duration) {
	defer s.recoverSession("rejoin")
	select {
	case <-time.After(wait): // a transfer while the client still loads is lost
	case <-s.ctx.Done():
		return
	}
	host, port, err := net.SplitHostPort(s.n.RejoinAddress)
	p, perr := strconv.ParseUint(port, 10, 16)
	if err != nil || perr != nil {
		s.disconnect(msg)
		return
	}
	s.sendClient(&packet.Transfer{Address: host, Port: uint16(p)})
	select {
	case <-time.After(5 * time.Second):
		s.disconnect(msg)
	case <-s.ctx.Done():
	}
}

func (s *switchSession) disconnect(msg string) {
	_ = s.writeClient(encodePacket(&packet.Disconnect{Message: msg}))
	s.cancel(errors.New("disconnected: " + msg))
}

// message sends the player a system chat line.
func (s *switchSession) message(format string, a ...any) {
	if s.reply != nil {
		if s.pp != nil {
			s.reply(text.Colourf(format, a...))
			return
		}
		if s.keepTags {
			s.reply(fmt.Sprintf(format, a...))
			return
		}
		s.reply(modTags.ReplaceAllString(fmt.Sprintf(format, a...), ""))
		return
	}
	s.sendClient(&packet.Text{TextType: packet.TextTypeRaw, Message: text.Colourf(format, a...)})
}

// join does the client's pack screen with the union of the network's packs, logs the player into the
// default server and hands its StartGame to the client with the union's blocks, items and entities.
func (s *switchSession) join() error {
	first := s.cfg.FirstServer
	if s.cfg.FirstServerFunc != nil {
		first = s.cfg.FirstServerFunc()
	}
	if s.startServer != "" {
		first = s.startServer // a split-screen player joins its host's server
	}
	rejoined := false
	if back := s.n.takeRejoin(s.id.XUID); back != "" {
		rejoined = true
		first = back // joining again for new packs: back to the server they were moving to
	}
	all := s.n.withFirstServer(s.n.joinOrder(s.proto, s.cd.ServerAddress), first, s.proto)
	if s.startServer == "" && s.cfg.OnlyAllowedFunc != nil && s.cfg.OnlyAllowedFunc() && !firstAllows(all, first, s.id.XUID) {
		s.log.Info("network: refused, not allowed on this world's server", "server", first, "xuid", s.id.XUID)
		return errors.New(OnlyAllowedMessage)
	}
	order := allowedServers(all, s.id.XUID) // a closed server (allowed) is left out for the others
	if s.java != nil {
		order = withoutJavaNative(order, s.java.Server) // Java players reach those with a Java transfer
	}
	if s.startServer == "" && !rejoined && len(order) > 0 {
		order = s.pluginFirstServer(order) // a plugin may pick another (plughooks.go)
	}
	s.log.Info("network: join order", "first", first, "order", serverNames(order))
	if len(order) == 0 {
		if len(all) > 0 {
			return errors.New(closedServerMessage)
		}
		return fmt.Errorf("no server here supports %s yet", proxy.VersionName(s.proto))
	}
	// The client gets the packs of a resource-packs = "on-join" server only when it joins to go
	// there; a split-screen player has what its host's client got.
	if s.host != nil {
		s.packsFor = s.host.packsFor
	} else {
		// Never those it took at an earlier join: it may have deleted them, and going there joins again.
		s.packsFor = s.n.unionVariant(order[0].Name)
		s.packGen = s.n.packGenFor(s.packsFor)
		s.baseGen = s.n.packGen.Load()
		s.onJoinGens = map[string]uint64{}
		for _, v := range variantNames(s.packsFor) {
			s.onJoinGens[v] = s.n.onJoinGenOf(v).Load()
		}
	}
	u, err := s.n.buildUnion(s.packsFor)
	if err != nil {
		return err
	}
	if len(u.missing) > 0 {
		s.log.Warn("network: some servers were never joined, their content is missing for this player", "servers", u.missing)
	}
	s.log.Info("network: resource packs for this join", "packs", len(u.packsInfo.TexturePacks), "onJoinPacksOf", s.packsFor)
	if s.host != nil {
		s.packKeys = s.host.packKeys // what the console has
	} else {
		s.packKeys = packKeys(u.packsInfo)
	}
	s.palette = u.palette
	s.ptUnion = u
	// The player joins the first server in order that answers with a world; the others are tried in
	// turn while the client loads the resource packs.
	// The dial is taken by join or, on every early return, closed by release: a link left open kept
	// a half-joined player on the backend, which then refused that player's next logins.
	jd := s.startJoinDial(order, func(server ServerConfig) (*link, error) { return s.openLink(server, true) })
	defer jd.release()

	if s.host != nil {
		// A split-screen player: the console has the packs already, and no handshake (as BDS).
		s.sendClient(&packet.PlayStatus{Status: packet.PlayStatusLoginSuccess})
	} else if err := s.packScreen(u); err != nil {
		return fmt.Errorf("resource packs: %w", err)
	}
	d := jd.take()
	if d.err != nil {
		return d.err
	}
	l, server := d.l, d.server
	kept := false // s.cur owns the link once set; until then an error return closes it
	defer func() {
		if !kept {
			l.close()
		}
	}()
	s.loginServer = server.Name
	if l.startGame.ClientSideGeneration {
		s.log.Info("network: the client builds the far chunks of this server itself (client-side generation)", "server", server.Name)
	}

	sg := *l.startGame
	_, bm, err := s.n.serverPalette(sg.Blocks, s.palette, sg.UseBlockNetworkIDHashes)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.clientRID, s.clientUID = sg.EntityRuntimeID, sg.EntityUniqueID
	s.dimension = sg.Dimension
	l.startGame.Blocks = nil // the palette has them; moves only compare StartGame's settings
	l.rw = newRewriter(sg.EntityRuntimeID, sg.EntityUniqueID, s.clientRID, s.clientUID, bm)
	s.itemIDs = map[string]int32{}
	for _, it := range u.items.Items {
		s.itemIDs[it.Name] = int32(it.RuntimeID)
	}
	s.setItems(l)
	s.cur = l
	kept = true
	s.mu.Unlock()

	// The client always numbers blocks by the union's palette: a server numbering by network hashes
	// (block network id hashes on, as a world a Bedrock client hosts) is renumbered like any other.
	useUnionBlocks(&sg, u)
	sg.Experiments = u.exps
	sg.PlayerMovementSettings.RewindHistorySize = u.rewind
	sg.ExperimentsPreviouslyToggled = len(u.exps) > 0
	if MultiPlayerOff {
		sg.MultiPlayerGame = false
	}
	if len(l.pre) > 0 {
		if err := s.writeClient(l.pre...); err != nil {
			return err
		}
		l.pre = nil
	}
	s.sendClient(&sg, u.items, u.actors)
	s.log.Info("network: joined", "server", server.Name, "blocksRenumbered", bm != nil)
	s.setBackendPing(l) // the server leg counts in /ping only for a server on another machine
	go s.readBackend(l, true)
	if s.host == nil && s.n.packRejoinNeeded(server, s.packsFor) {
		// The servers before it in order did not answer: the player landed on an on-join server
		// without its packs, and joins again to get them once the client has loaded.
		s.packRejoin(server, 3*time.Second)
	}
	return nil
}

const (
	packStallTimeout  = 5 * time.Minute  // without a packet on the pack screen
	packScreenTimeout = 45 * time.Minute // the whole pack screen
	maxPackQueue      = 8 << 20
	// maxClientQueue is the most unsent data kept for a client: past it, it no longer keeps up.
	maxClientQueue = 64 << 20
)

// unsent is how many bytes written to conn its peer has not taken yet, 0 when the transport can't tell.
func unsent(conn net.Conn) uint64 {
	if b, ok := conn.(interface{ BufferedAmount() uint64 }); ok {
		return b.BufferedAmount()
	}
	return 0
}

// packScreen gives the client the union's resource packs: the relay serves them itself.
func (s *switchSession) packScreen(u *union) error {
	s.sendClient(&packet.PlayStatus{Status: packet.PlayStatusLoginSuccess}, u.packsInfo)
	packStart := time.Now()
	// Aborted, not a read deadline: NetherNet has none.
	stalled := time.AfterFunc(packStallTimeout, func() {
		s.cancel(errors.New("no answer on the resource pack screen"))
		abortLogin(s.conn)
	})
	defer stalled.Stop()
	for {
		pks, err := s.client.ReadPackets()
		if err != nil {
			return err
		}
		if left := packScreenTimeout - time.Since(packStart); left > 0 {
			stalled.Reset(min(packStallTimeout, left))
		}
		for _, raw := range pks {
			id, payload, err := splitPacket(raw)
			if err != nil {
				return err
			}
			if !s.startSeen { // the first packet after the login, for the login check
				s.startSeen, s.startFirst = true, id
			}
			switch id {
			case packet.IDResourcePackClientResponse:
				var pk packet.ResourcePackClientResponse
				if err := decodeInto(&pk, payload); err != nil {
					return err
				}
				switch pk.Response {
				case packet.PackResponseRefused:
					return errors.New("the client refused the resource packs")
				case packet.PackResponseSendPacks:
					for _, key := range pk.PacksToDownload {
						p := s.n.pack(key)
						if p == nil {
							return fmt.Errorf("client asked for unknown pack %s", key)
						}
						s.sendClient(&packet.ResourcePackDataInfo{
							UUID: key, DataChunkSize: packChunkSize,
							ChunkCount: uint32((p.length() + packChunkSize - 1) / packChunkSize),
							Size:       uint64(p.length()), Hash: p.hash, PackType: packet.ResourcePackTypeResources,
						})
					}
				case packet.PackResponseAllPacksDownloaded:
					s.sendClient(u.packStack)
				case packet.PackResponseCompleted:
					return nil
				}
			case packet.IDResourcePackChunkRequest:
				var pk packet.ResourcePackChunkRequest
				if err := decodeInto(&pk, payload); err != nil {
					return err
				}
				p := s.n.pack(pk.UUID)
				if p == nil {
					return fmt.Errorf("client asked for a chunk of unknown pack %s", pk.UUID)
				}
				off := int(pk.ChunkIndex) * packChunkSize
				if off < 0 || off >= p.length() {
					return fmt.Errorf("pack %s chunk %d out of range", pk.UUID, pk.ChunkIndex)
				}
				end := min(off+packChunkSize, p.length())
				data, err := p.chunk(off, end)
				if err != nil {
					return fmt.Errorf("pack %s chunk %d: %w", pk.UUID, pk.ChunkIndex, err)
				}
				// The client gets the next chunk once it has taken most of those before: a slow one, or one
				// that asks without reading, must not queue the whole pack here again and again.
				for unsent(s.conn) > maxPackQueue {
					select {
					case <-s.ctx.Done():
						return context.Cause(s.ctx)
					case <-time.After(20 * time.Millisecond):
					}
				}
				s.sendClient(&packet.ResourcePackChunkData{UUID: pk.UUID, ChunkIndex: uint32(pk.ChunkIndex), DataOffset: uint64(off), Data: data})
			case packet.IDClientCacheStatus:
				// Backends are always told the client has no blob cache (see openLink).
				var pk packet.ClientCacheStatus
				if decodeInto(&pk, payload) == nil && !s.cacheSeen {
					s.cacheSeen, s.cacheOn = true, pk.Enabled
				}
			}
		}
	}
}

// openLink dials a server and logs the player in; the link's reader handles its pack screen and
// reports StartGame by closing l.started.
// joining: a first join (join), whose StartGame the client gets.
func (s *switchSession) openLink(server ServerConfig, joining bool) (*link, error) {
	// allowed is about players and checked here, where every player's link is dialed. Beacon's
	// own probes (learn, packs) dial a private server too: without its packs and content its
	// players got no packs (flat, admins only: packs=0).
	if !server.Allows(s.id.XUID) {
		return nil, fmt.Errorf("%s is private", server.Name)
	}
	ctx, cancel := context.WithTimeout(s.ctx, backendDialTimeout)
	defer cancel()
	c, conn, err := s.n.dialServer(ctx, server, server.backendProtocol(s.proto), s.id, s.backendClientData(server, joining), s.conn.RemoteAddr().String(), s.backendLoginToken())
	if err != nil {
		return nil, err
	}
	l := &link{server: server, c: c, conn: conn, started: make(chan struct{}), closed: make(chan struct{})}
	go s.readLogin(l)
	return l, nil
}

// readLogin plays the client's side of a backend's join up to StartGame, then hands over to
// readBackend (for a switch) or leaves it to join (for the first server).
func (s *switchSession) readLogin(l *link) {
	defer s.recoverSession("readLogin")
	for {
		pks, err := l.c.ReadPackets()
		if err != nil {
			l.err = err
			l.close()
			return
		}
		for i, raw := range pks {
			id, payload, err := splitPacket(raw)
			if err != nil {
				l.err = err
				l.close()
				return
			}
			switch id {
			case packet.IDPlayStatus:
				var pk packet.PlayStatus
				_ = decodeInto(&pk, payload)
				if pk.Status == packet.PlayStatusLoginSuccess {
					_ = l.c.WritePacket(&packet.ClientCacheStatus{Enabled: false})
					continue
				}
				if pk.Status != packet.PlayStatusPlayerSpawn {
					l.err = fmt.Errorf("login refused (status %d)", pk.Status)
					l.close()
					return
				}
			case packet.IDDisconnect:
				var pk packet.Disconnect
				_ = decodeInto(&pk, payload)
				l.err = errors.New(text.Clean(pk.Message))
				l.close()
				return
			case packet.IDResourcePacksInfo:
				s.record(l.server.Name, id, payload)
				_ = l.c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseAllPacksDownloaded})
				continue
			case packet.IDResourcePackStack:
				s.record(l.server.Name, id, payload)
				_ = l.c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseCompleted})
				continue
			case packet.IDStartGame:
				sg := &packet.StartGame{}
				if err := decodeInto(sg, payload); err != nil {
					l.err = err
					l.close()
					return
				}
				s.record(l.server.Name, id, payload)
				l.startGame = sg
				// The rest of this batch belongs to the game: queue it for readBackend.
				l.c.Requeue(pks[i+1:])
				close(l.started)
				return
			case packet.IDItemRegistry, packet.IDAvailableActorIdentifiers, packet.IDBiomeDefinitionList:
				// Registries: the client gets the union's, never a server's own.
				if id == packet.IDItemRegistry && l.itemReg != nil {
					continue
				}
				s.record(l.server.Name, id, payload)
				if id == packet.IDItemRegistry {
					reg := &packet.ItemRegistry{}
					if decodeInto(reg, payload) == nil {
						stripItemData(reg)
						l.itemReg = reg
					}
				}
			default:
				l.pre = append(l.pre, bytes.Clone(raw)) // a copy: raw keeps its whole batch in memory
			}
		}
	}
}

// readBackend pumps a link's packets to the client for as long as it is the player's server (or the
// one they are moving to). first is the link of the first join, whose registry packets were already
// replaced by the union's.
func (s *switchSession) readBackend(l *link, first bool) {
	defer s.recoverSession("readBackend")
	defer func() {
		l.close()
		s.backendGone(l)
	}()
	var out [][]byte
	for {
		pks, err := l.c.ReadPackets()
		if err != nil {
			if l.err == nil {
				l.err = err
			}
			return
		}
		out = out[:0] // forward is done with it: queues copy, and writes are synchronous
		for _, raw := range pks {
			id, payload, err := splitPacket(raw)
			if err != nil {
				l.err = err
				return
			}
			sub := subClientOf(raw)
			s.debugPacket("server", headerValue(raw), id, payload)
			if sub != 0 && s.host == nil { // a passed-through guest's packet
				if rw := s.passGuestToClient(l, raw, id, payload); rw != nil {
					out = append(out, rw)
				}
				continue
			}
			switch id {
			case packet.IDItemRegistry, packet.IDAvailableActorIdentifiers, packet.IDBiomeDefinitionList:
				// Only a server's first item list is its registry: Dragonfly sends a second, short
				// one (its custom items again) after the spawn, which must not replace it.
				if id == packet.IDItemRegistry && l.itemReg != nil {
					continue
				}
				s.record(l.server.Name, id, payload)
				if id == packet.IDItemRegistry {
					reg := &packet.ItemRegistry{}
					if decodeInto(reg, payload) == nil {
						stripItemData(reg)
						l.itemReg = reg
						s.setItems(l)
					}
				}
				if id == packet.IDBiomeDefinitionList && first {
					break // the first server's biomes are the client's
				}
				continue
			case packet.IDDisconnect:
				var pk packet.Disconnect
				_ = decodeInto(&pk, payload)
				l.err = &kickError{msg: pk.Message, code: pk.Reason}
				s.log.Info("network: server sent a disconnect", "server", l.server.Name, "reasonCode", pk.Reason, "message", text.Clean(pk.Message))
				return
			case packet.IDPlayStatus:
				var pk packet.PlayStatus
				_ = decodeInto(&pk, payload)
				if pk.Status == packet.PlayStatusPlayerSpawn {
					s.onSpawn(l)
					if !first {
						continue // the client already spawned once
					}
				}
			case packet.IDRespawn:
				s.observeRespawn(l, payload)
			case packet.IDUpdateAbilities:
				if op, ok := operatorAbilities(payload, l.startGame); ok {
					l.op = op
				}
			case packet.IDAvailableCommands:
				s.mu.Lock()
				s.commandList = bytes.Clone(raw)
				s.mu.Unlock()
				raw = s.injectCommands(raw, payload)
			}
			rw, err := l.rw.rewrite(raw, true, s.pool)
			if err != nil {
				s.log.Debug("network: could not rewrite a packet, dropped", "id", id, "err", err)
				continue
			}
			if (id == packet.IDPlayerList || id == packet.IDPlayerSkin) && TrustSkins.Load() {
				rw = trustSkins(rw)
			}
			if channel, data, ok := scriptMessage(id, payload); ok {
				if h := pluginHooks(); h != nil {
					h.ServerMessage(s.playerInfo(), channel, data)
				}
				continue
			}
			if h := pluginHooks(); h != nil && h.WantsPacket(true, id) {
				if rw = s.pluginPacket(h, true, rw); rw == nil {
					continue
				}
			}
			out = append(out, rw)
		}
		if !s.forward(l, out) {
			return
		}
	}
}

type kickError struct {
	msg  string
	code int32 // the Disconnect packet's reason (packet.DisconnectReasonXxx)
}

func (k *kickError) Error() string { return "kicked: " + text.Clean(k.msg) }

// forward passes a link's packets on if it is the player's server, or queues them while the link is
// the target of a move that is not wired yet. It reports false once the link is abandoned.
func (s *switchSession) forward(l *link, pks [][]byte) bool {
	s.forwardMu.Lock()
	defer s.forwardMu.Unlock()
	return s.forwardHeld(l, pks)
}

// forwardHeld is forward with forwardMu held.
func (s *switchSession) forwardHeld(l *link, pks [][]byte) bool {
	if scrub := s.scrub && !l.op; scrub || opFilterDebug {
		for i, raw := range pks {
			out := scrubForPlayer(raw)
			if len(out) == 0 || len(raw) == 0 || &out[0] == &raw[0] {
				continue
			}
			if scrub {
				pks[i] = withSub(raw, out)
			}
			s.noteScrubbed(raw, scrub)
		}
	}
	s.mu.Lock()
	if t := s.transfer; t != nil && t.l == l && t.queueing {
		t.queue = append(t.queue, pks...)
		s.mu.Unlock()
		return true
	}
	if s.cur != l {
		s.mu.Unlock()
		return false
	}
	for _, raw := range pks {
		if subClientOf(raw) != 0 {
			continue // a guest's packets (passthrough) are not the host's
		}
		s.track(raw)
		s.observeSettle(l, raw) // see dimreplay.go
	}
	s.mu.Unlock()
	if len(pks) == 0 {
		return true
	}
	pks = s.insp.batch(l.server.Name, pks)
	if err := s.writeClient(pks...); err != nil {
		s.cancel(fmt.Errorf("write to client: %w", err))
		return false
	}
	s.wroteSeamlessGround(l)
	return true
}

// backendGone handles a link ending. The player's own server ending sends them to the default server
// (when it is another one) or disconnects them with the server's reason.
func (s *switchSession) backendGone(l *link) {
	s.mu.Lock()
	t := s.transfer
	cur := s.cur
	s.mu.Unlock()
	if t != nil && t.l == l {
		if !t.reattach {
			t.fail(s, "the server closed the connection: "+errText(l.err))
			return
		}
		t.abandon(s) // a held player's server fell over again while they were put back on it
	}
	if cur != l || s.ctx.Err() != nil {
		return
	}
	reason := errText(l.err)
	var kick *kickError
	if errors.As(l.err, &kick) {
		reason = kick.msg
	}
	if s.startHold(l, reason) {
		return // a server with a hold that went down: the player waits for it (hold.go)
	}
	s.moveAway(l.server.Name, reason)
}

// moveAway sends a player whose server let them go for reason to another one. Like Velocity's
// server list: the player goes to the first other server (the default one first), for example
// while their server restarts. Only with none left are they disconnected.
func (s *switchSession) moveAway(from, reason string) {
	order := s.moveAwayOrder(from)
	if h := pluginHooks(); h != nil {
		server, disconnect := h.Kicked(s.playerInfo(), from, reason, serverNames(order))
		if disconnect != "" {
			s.disconnect(disconnect)
			return
		}
		if to := s.n.server(server); to != nil && !strings.EqualFold(to.Name, from) {
			order = append([]ServerConfig{*to}, withoutServer(order, to.Name)...)
		}
	}
	s.moveAwayTo(from, reason, order, false)
}

// moveAwayTo is moveAway over the servers left to try; again: one before them could not be reached.
func (s *switchSession) moveAwayTo(from, reason string, order []ServerConfig, again bool) {
	for i, other := range order {
		s.log.Info("network: server ended the connection, moving the player to another server", "server", from, "to", other.Name, "reason", reason)
		if err := s.requestSwitchElse(other, reason, again, func() { s.moveAwayTo(from, reason, order[i+1:], true) }); err == nil {
			return
		}
	}
	if again {
		reason = serverDownMessage // the reason is in their chat already
	}
	s.disconnect(reason)
}

// moveAwayOrder is where moveAway tries to send a player whose server from let them go: the other
// servers in order, the ones the client can play on as it is before those that would send it to
// join again for their resource packs (resource-packs = "on-join").
func (s *switchSession) moveAwayOrder(from string) []ServerConfig {
	var now, later []ServerConfig
	for _, other := range s.n.orderedServers() {
		if strings.EqualFold(other.Name, from) {
			continue
		}
		if s.n.packRejoinNeeded(other, s.packsFor) {
			later = append(later, other)
		} else {
			now = append(now, other)
		}
	}
	return append(now, later...)
}

// closedServerMessage is what a player not in a server's allowed list is told when trying to go there.
const closedServerMessage = "That server is closed."

// allowedServers is the servers of order the player of xuid may join.
// OnlyAllowedMessage is what a player sees when an only-allowed world refuses them.
const OnlyAllowedMessage = "This world is invite-only."

// firstAllows reports whether the server named first (as the world sends its players there) lets
// xuid join. No such server among order (unknown, or not for this version): the normal join order
// applies, so it allows.
func firstAllows(order []ServerConfig, first, xuid string) bool {
	if first == "" && len(order) > 0 {
		first = order[0].Name // the world's server is the join order's first
	}
	for _, s := range order {
		if strings.EqualFold(s.Name, first) {
			return s.Allows(xuid)
		}
	}
	return true
}

func allowedServers(order []ServerConfig, xuid string) []ServerConfig {
	out := make([]ServerConfig, 0, len(order))
	for _, s := range order {
		if s.Allows(xuid) {
			out = append(out, s)
		}
	}
	return out
}

func errText(err error) string {
	if err == nil {
		return "connection closed"
	}
	if errors.Is(err, net.ErrClosed) {
		return "connection closed"
	}
	return err.Error()
}

// readClient pumps the client's packets to its server.
func (s *switchSession) readClient() {
	defer s.recoverSession("readClient")
	for {
		pks, err := s.readPackets()
		if err != nil {
			s.cancel(fmt.Errorf("client: %w", err))
			return
		}
		if s.host == nil {
			pks = s.routeSubClients(pks) // split-screen players' packets go to their own sessions
		}
		if s.packets.over(len(pks)) {
			s.log.Warn("player disconnected: packet rate limit", "packets", len(pks), "kinds", packetKinds(pks))
			s.disconnect(tooManyPacketsMessage)
			return
		}
		s.mu.Lock()
		cur, t, held := s.cur, s.transfer, s.hold != nil
		s.mu.Unlock()
		out := make([][]byte, 0, len(pks))
		for _, raw := range pks {
			id, payload, err := splitPacket(raw)
			if err != nil {
				s.cancel(err)
				return
			}
			sub := clientSubClient(raw)
			s.debugPacket("client", headerValue(raw), id, payload)
			if _, _, ok := scriptMessage(id, payload); ok {
				continue // only plugins send servers these
			}
			if h := pluginHooks(); h != nil && sub == clientSubOf(s) && h.WantsPacket(false, id) {
				if raw = s.pluginPacket(h, false, raw); raw == nil {
					continue
				}
				if _, payload, err = splitPacket(raw); err != nil {
					continue
				}
			}
			if sub != 0 && s.host == nil { // only passed-through guests' packets are left here
				if held || (t != nil && t.l != cur) {
					continue
				}
				if rw := s.passGuestToServer(cur, raw, id); rw != nil {
					out = append(out, rw)
				}
				continue
			}
			if t != nil && t.screenless() && !t.released.Load() && (id == packet.IDPlayerAuthInput || id == packet.IDMovePlayer) {
				continue // do not feed old-world movement to the new backend
			}
			if !s.insp.client(id, payload) {
				continue // the answer to a mark, or an action a plugin undid
			}
			if id != packet.IDPlayerAuthInput {
				s.logSettlingPacket(id)
			}
			switch id {
			case packet.IDClientCacheStatus:
				continue
			case packet.IDPlayerSkin:
				s.noteSkin(payload)
			case packet.IDRequestChunkRadius:
				var pk packet.RequestChunkRadius
				if decodeInto(&pk, payload) == nil {
					s.mu.Lock()
					s.chunkRadius, s.maxRadius = pk.ChunkRadius, pk.MaxChunkRadius
					s.mu.Unlock()
				}
			case packet.IDPlayerAuthInput:
				if s.settling.Load() && s.unsettled(payload) {
					continue
				}
			case packet.IDPlayerAction:
				var pk packet.PlayerAction
				if decodeInto(&pk, payload) == nil {
					if pk.ActionType == protocol.PlayerActionDimensionChangeDone && t != nil && t.dimChangeDone(s) {
						continue
					}
					if pk.ActionType == protocol.PlayerActionRespawn && s.takeProxyRespawn() {
						s.sendClient(&packet.ActorEvent{EntityRuntimeID: s.clientRID, EventType: actorEventRespawn})
						continue
					}
				}
			case packet.IDRespawn:
				s.mu.Lock()
				pr := s.proxyRespawn
				s.mu.Unlock()
				if pr {
					continue
				}
			case packet.IDSubChunkRequest:
				// Mid-move the requests are for the relay's own empty chunks; and a server that
				// doesn't use request mode kicks a client that sends one. Both get air from here.
				if (t != nil && t.inPhase1()) || (cur != nil && !s.n.usesRequestMode(cur.server.Name)) {
					var pk packet.SubChunkRequest
					if decodeInto(&pk, payload) == nil {
						s.mu.Lock()
						dim := s.dimension
						s.mu.Unlock()
						if (t == nil || !t.inPhase1()) && pk.Dimension == dim {
							// For the dimension the player is in, on a server that sends whole
							// columns: answered from those columns, see subserve.go.
							s.serveSubChunks(&pk)
							continue
						}
						s.sendClient(airSubChunks(&pk))
						if false {
							// A request for the dimension the player is in now, on a server that
							// sends columns whole: the client still has a column of the server it
							// came from at that place (two lobbies at the same coordinates). It
							// waits for an answer, and the air wipes the new server's column:
							// that one is sent again, see wiped in dimreplay.go.
							s.noteWiped(cur, &pk)
							s.log.Debug("network: sub-chunk request on a whole-column server", "base", pk.Position, "offsets", len(pk.Offsets))
						}
					}
					continue
				}
				if req := new(packet.SubChunkRequest); decodeInto(req, payload) == nil {
					rest := s.placeholderSubChunks(req) // the relay's own columns: placeholders.go
					if rest == nil {
						continue
					}
					if rest != req {
						raw = encodePacket(rest)
					}
				}
			case packet.IDContainerClose:
				var pk packet.ContainerClose
				if decodeInto(&pk, payload) == nil {
					s.mu.Lock()
					delete(s.containers, pk.WindowID)
					s.mu.Unlock()
				}
			case packet.IDText:
				var pk packet.Text
				if decodeInto(&pk, payload) == nil && pk.TextType == packet.TextTypeChat && !s.javaProxied() && (s.mutedNow() || s.derivedID && s.host.mutedNow()) {
					continue
				} else if pk.TextType == packet.TextTypeChat {
					if h := pluginHooks(); h != nil {
						msg, ok := h.Chat(s.playerInfo(), pk.Message)
						if !ok {
							continue
						}
						if msg != pk.Message {
							pk.Message = msg
							raw = withSub(raw, encodePacket(&pk))
						}
					}
				}
			case packet.IDModalFormResponse:
				var pk packet.ModalFormResponse
				if decodeInto(&pk, payload) == nil && isPluginForm(pk.FormID) {
					s.pluginFormResponse(&pk)
					continue
				}
			case packet.IDCommandRequest:
				var pk packet.CommandRequest
				if decodeInto(&pk, payload) != nil {
					break
				}
				if h := pluginHooks(); h != nil {
					line, ok := h.Command(s.playerInfo(), pk.CommandLine)
					if !ok {
						continue
					}
					if line != pk.CommandLine {
						pk.CommandLine = line
						raw = withSub(raw, encodePacket(&pk))
					}
				}
				if !s.leftToProxy(pk.CommandLine) && (s.mutedCommand(pk.CommandLine) || !pluginOwns(pk.CommandLine) && (s.handleModeration(pk.CommandLine) || s.handleCommand(pk.CommandLine))) {
					s.noteStaffCommand(pk.CommandLine)
					continue
				}
				if h := pluginHooks(); h != nil && h.RunCommand(s.playerInfo(), pk.CommandLine, s.say) {
					continue // a plugin's command
				}
				// A bare /geyser is admin-only in Geyser: show players its help instead.
				if strings.EqualFold(strings.TrimSpace(pk.CommandLine), "/geyser") {
					pk.CommandLine = "/geyser help"
					raw = encodePacket(&pk)
				}
			}
			if cur == nil || (t != nil && t.l != cur) || held {
				continue // mid-move, or held while the server is down (hold.go): nothing to send to yet
			}
			rw, err := cur.rw.rewrite(raw, false, s.pool)
			if err != nil {
				continue
			}
			out = append(out, rw)
		}
		if cur != nil && len(out) > 0 {
			s.debugSent("to-server", out)
			if err := cur.c.WritePackets(out); err != nil {
				// The backend side notices and handles its own end.
				continue
			}
		}
	}
}

func (s *switchSession) takeProxyRespawn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.proxyRespawn {
		return false
	}
	s.proxyRespawn = false
	return true
}

// onSpawn handles a backend's PlayStatus PlayerSpawn.
func (s *switchSession) onSpawn(l *link) {
	s.mu.Lock()
	l.spawned = true
	t := s.transfer
	s.mu.Unlock()
	if t != nil && t.l == l {
		t.onPlayStatus(s)
		return
	}
	// The first join: the client sends SetLocalPlayerAsInitialised itself.
}

func (s *switchSession) observeRespawn(l *link, payload []byte) {
	var pk packet.Respawn
	if decodeInto(&pk, payload) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.Debug("network: respawn packet from server", "state", pk.State, "server", l.server.Name, "current", s.cur == l, "position", pk.Position)
	switch pk.State {
	case packet.RespawnStateSearchingForSpawn:
		if s.cur == l {
			s.dead = true
		}
	case packet.RespawnStateReadyToSpawn:
		if s.cur == l {
			s.dead = false
		}
		if t := s.transfer; t != nil && t.l == l {
			if t.screenless() {
				s.moveSeamlessSpawnLocked(t, pk.Position, t.rot)
			} else {
				t.spawn = pk.Position
			}
		}
	}
}

// track updates what the client has from the server, from a packet as the client gets it. s.mu held.
func (s *switchSession) track(raw []byte) {
	id, payload, err := splitPacket(raw)
	if err != nil {
		return
	}
	switch id {
	case packet.IDMovePlayer:
		if t := s.transfer; t != nil && t.screenless() && !t.released.Load() {
			var pk packet.MovePlayer
			if decodeInto(&pk, payload) == nil && pk.EntityRuntimeID == s.clientRID {
				s.moveSeamlessSpawnLocked(t, pk.Position, mgl32.Vec2{pk.Pitch, pk.Yaw})
			}
		}
	case packet.IDAddActor:
		var pk packet.AddActor
		if decodeInto(&pk, payload) == nil {
			s.entities[pk.EntityUniqueID] = true
			for _, lk := range pk.EntityLinks {
				s.trackLink(lk)
			}
		}
	case packet.IDAddPlayer:
		var pk packet.AddPlayer
		if decodeInto(&pk, payload) == nil {
			s.entities[pk.AbilityData.EntityUniqueID] = true
		}
	case packet.IDAddItemActor:
		var pk packet.AddItemActor
		if decodeInto(&pk, payload) == nil {
			s.entities[pk.EntityUniqueID] = true
		}
	case packet.IDAddPainting:
		var pk packet.AddPainting
		if decodeInto(&pk, payload) == nil {
			s.entities[pk.EntityUniqueID] = true
		}
	case packet.IDRemoveActor:
		var pk packet.RemoveActor
		if decodeInto(&pk, payload) == nil {
			delete(s.entities, pk.EntityUniqueID)
			delete(s.links, pk.EntityUniqueID)
		}
	case packet.IDSetActorLink:
		var pk packet.SetActorLink
		if decodeInto(&pk, payload) == nil {
			s.trackLink(pk.EntityLink)
		}
	case packet.IDPlayerList:
		var pk packet.PlayerList
		if decodeInto(&pk, payload) == nil {
			for _, e := range pk.Entries {
				if e.ActionType == protocol.PlayerListActionAdd {
					s.players[e.UUID] = true
				} else {
					delete(s.players, e.UUID)
				}
			}
		}
	case packet.IDSetDisplayObjective:
		var pk packet.SetDisplayObjective
		if decodeInto(&pk, payload) == nil {
			s.objectives[pk.ObjectiveName] = true
		}
	case packet.IDRemoveObjective:
		var pk packet.RemoveObjective
		if decodeInto(&pk, payload) == nil {
			delete(s.objectives, pk.ObjectiveName)
		}
	case packet.IDSetScore:
		var pk packet.SetScore
		if decodeInto(&pk, payload) == nil {
			for _, e := range pk.Entries {
				if e.IdentityType == protocol.ScoreboardIdentityRemove {
					delete(s.scores, e.EntryID)
				} else {
					s.scores[e.EntryID] = e
				}
			}
		}
	case packet.IDLocatorBar:
		var pk packet.LocatorBar
		if decodeInto(&pk, payload) == nil {
			for _, w := range pk.Waypoints {
				switch w.Action {
				case protocol.WaypointActionAdd:
					s.waypoints[w.GroupHandle] = true
				case protocol.WaypointActionRemove:
					delete(s.waypoints, w.GroupHandle)
				}
			}
		}
	case packet.IDBossEvent:
		var pk packet.BossEvent
		if decodeInto(&pk, payload) == nil {
			switch pk.EventType {
			case packet.BossEventShow:
				s.bossBars[pk.BossEntityUniqueID] = true
			case packet.BossEventHide:
				delete(s.bossBars, pk.BossEntityUniqueID)
			}
		}
	case packet.IDContainerOpen:
		var pk packet.ContainerOpen
		if decodeInto(&pk, payload) == nil {
			s.containers[pk.WindowID] = pk.ContainerType
		}
	case packet.IDContainerClose:
		var pk packet.ContainerClose
		if decodeInto(&pk, payload) == nil {
			delete(s.containers, pk.WindowID)
		}
	case packet.IDPlayerFog:
		var pk packet.PlayerFog
		if decodeInto(&pk, payload) == nil {
			s.fog = len(pk.Stack) > 0
		}
	case packet.IDUpdateClientInputLocks:
		var pk packet.UpdateClientInputLocks
		if decodeInto(&pk, payload) == nil {
			s.inputLocks = pk.Locks
		}
	case packet.IDSetHud:
		var pk packet.SetHud
		if decodeInto(&pk, payload) == nil {
			for _, e := range pk.Elements {
				if pk.Visibility == packet.HudVisibilityHide {
					s.hiddenHud[e] = true
				} else {
					delete(s.hiddenHud, e)
				}
			}
		}
	case packet.IDNetworkChunkPublisherUpdate:
		s.notePublisher(payload)
	case packet.IDChangeDimension:
		var pk packet.ChangeDimension
		if decodeInto(&pk, payload) == nil {
			s.dimension = pk.Dimension
			s.forgetColumns()
			s.forgetSwitchChunks()
		}
	case packet.IDSubChunk:
		if s.awaitGround == nil && (s.transfer == nil || !s.transfer.screenless()) {
			return
		}
		var pk packet.SubChunk
		if decodeInto(&pk, payload) != nil {
			return
		}
		for _, e := range pk.SubChunkEntries {
			col := [2]int32{pk.Position[0] + int32(e.Offset[0]), pk.Position[2] + int32(e.Offset[2])}
			if pk.Dimension != s.dimension {
				continue
			}
			if col == s.awaitCol {
				if s.awaitSecs == nil {
					s.awaitSecs = map[int32]bool{}
				}
				// Any answer counts as arrived: an error result means the server sends nothing there.
				s.awaitSecs[pk.Position[1]+int32(e.Offset[1])] = e.Result == protocol.SubChunkResultSuccess
				if !s.spawnGroundLocked() {
					continue
				}
			}
			if e.Result == protocol.SubChunkResultSuccess || e.Result == protocol.SubChunkResultSuccessAllAir {
				s.noteSeamlessGroundLocked(col)
			}
			if (s.transfer == nil || !s.transfer.screenless()) && s.awaitGround != nil && col == s.awaitCol {
				close(s.awaitGround) // the ground at the spawn is on its way to the client
				s.awaitGround = nil
				break
			}
		}
	case packet.IDLevelChunk:
		// Only the head is read: the blocks are kept raw (keepColumn) and never decoded here.
		if h, ok := readChunkHead(payload); ok {
			s.rememberSwitchChunk(h)
			if h.dimension == s.dimension && !h.requestMode && h.count > 0 {
				s.noteSeamlessGroundLocked([2]int32{h.pos[0], h.pos[1]})
			}
			pk := packet.LevelChunk{Position: h.pos, CacheEnabled: h.cache}
			if h.requestMode {
				pk.SubChunkLimit = protocol.Option(h.limit)
			}
			delete(s.placeholders, [2]int32{pk.Position[0], pk.Position[1]}) // the server's own chunk now
			s.keepColumn(&pk, raw)
			// An empty column (no sub-chunks) comes whole from servers that use request mode for the
			// rest: it says nothing about the server's mode. Counting it flipped the network-wide flag
			// with every empty column any player got, and a move landing right after one answered all
			// its requests with air.
			if h.requestMode || h.count > 0 {
				s.subChunkMode = h.requestMode
				if s.cur != nil {
					s.n.requestMode.Store(s.cur.server.Name, s.subChunkMode)
				}
			}
		}
	case packet.IDUpdateAttributes:
		if v, ok := peekVaruint64(payload); !ok || v != s.clientRID {
			return
		}
		var pk packet.UpdateAttributes
		if decodeInto(&pk, payload) == nil {
			for _, a := range pk.Attributes {
				if a.Name == "minecraft:health" {
					if (a.Value <= 0) != s.dead {
						s.log.Info("network: health seen", "value", a.Value, "max", a.Max, "server", nameOf(s.cur))
					}
					s.dead = a.Value <= 0
				}
			}
		}
	}
}

func (s *switchSession) trackLink(lk protocol.EntityLink) {
	if lk.Type == protocol.EntityLinkRemove {
		delete(s.links, lk.RiddenEntityUniqueID)
	} else {
		s.links[lk.RiddenEntityUniqueID] = lk.RiderEntityUniqueID
	}
}

// requestSwitch moves the player to a server in the background. reason, when set, is why their
// server sent them away (shown to them).
func (s *switchSession) requestSwitch(server ServerConfig, reason string) error {
	return s.requestSwitchElse(server, reason, false, nil)
}

// requestSwitchElse is requestSwitch with what to do for a player left without a server because the
// move failed (nil: disconnect them). told: they have seen the reason.
func (s *switchSession) requestSwitchElse(server ServerConfig, reason string, told bool, orElse func()) error {
	if s.pp != nil {
		return s.n.movePlugin(s.id.XUID, server) // the plugin moves its player
	}
	if handled, err := s.javaMove(server); handled {
		return err
	}
	if err := s.checkSwitch(server, reason); err != nil {
		return err
	}
	go s.switchToElse(server, reason, told, orElse)
	return nil
}

// checkSwitch reports why the player can't be moved to server now, if so.
func (s *switchSession) checkSwitch(server ServerConfig, reason string) error {
	if !server.Allows(s.id.XUID) {
		return errors.New(closedServerMessage)
	}
	if !server.Accepts(s.proto) {
		return errors.New(server.versionMessage(s.proto))
	}
	s.mu.Lock()
	if s.cur == nil {
		// Still joining (on the resource pack screen): the join holds its own login to a
		// server, and a second one is refused as a duplicate. The join itself picks the server.
		s.mu.Unlock()
		return errors.New("still joining")
	}
	if s.transfer != nil {
		s.mu.Unlock()
		return errors.New("already being moved to another server")
	}
	if s.cur != nil && strings.EqualFold(s.cur.server.Name, server.Name) && reason == "" {
		s.mu.Unlock()
		return fmt.Errorf("already on %s", server.Name)
	}
	s.mu.Unlock()
	return nil
}

func registerBackendPingIf(xuid string, conn backendConn) {
	if r, ok := conn.(latencyReporter); ok {
		registerBackendPing(xuid, r)
	}
}

var _ = mgl32.Vec3{}

// setItems builds a link's item renumbering from its server's item list, if it came.
// clientBlockItems is the client's custom block items: item id -> the client runtime id of the
// block with the same name (the default, first state).
func (s *switchSession) clientBlockItems() map[int32]uint32 {
	out := map[int32]uint32{}
	first := map[string]uint32{}
	for i, st := range s.palette.states {
		if _, ok := first[st.Name]; !ok {
			first[st.Name] = uint32(i)
		}
	}
	for _, name := range s.palette.custom {
		if id, ok := s.itemIDs[name]; ok {
			out[id] = first[name]
		}
	}
	return out
}

// stripItemData drops a server's item NBT: only names and numbers are used (newItemMap), and the
// data is most of the list's size, kept once per player.
func stripItemData(reg *packet.ItemRegistry) {
	for i := range reg.Items {
		reg.Items[i].Data = nil
	}
}

func (s *switchSession) setItems(l *link) {
	if l.itemReg == nil || l.rw == nil {
		return
	}
	if l.rw.blockItems == nil {
		l.rw.blockItems = s.clientBlockItems()
	}
	m := newItemMap(l.itemReg.Items, s.itemIDs)
	l.rw.items.Store(m)
	var shields [2]int32
	for _, it := range l.itemReg.Items {
		if it.Name == "minecraft:shield" {
			shields[0] = int32(it.RuntimeID)
		}
	}
	shields[1] = s.itemIDs["minecraft:shield"]
	l.rw.shields.Store(&shields)
	if m != nil {
		s.log.Info("network: items renumbered for this server", "server", l.server.Name)
	}
}

// awaitSpawnColumnLocked returns a channel closed once the server's own sub-chunks for the column
// of pos have passed to the client. s.mu held.
func (s *switchSession) awaitSpawnColumnLocked(pos mgl32.Vec3) chan struct{} {
	ch := make(chan struct{})
	s.awaitGround = ch
	s.awaitCol = [2]int32{int32(math.Floor(float64(pos[0]))) >> 4, int32(math.Floor(float64(pos[2]))) >> 4}
	// pos is the eye position (StartGame/Respawn); the block under the feet is about 1.7 lower.
	s.awaitFeet = int32(math.Floor(float64(pos[1])-1.72)) >> 4
	s.awaitSecs = nil
	return ch
}

// spawnGroundLocked reports whether the sections at the spawn feet have arrived: the feet section
// with blocks, or it and the section below. s.mu held.
func (s *switchSession) spawnGroundLocked() bool {
	feet, ok := s.awaitSecs[s.awaitFeet]
	if !ok {
		return false
	}
	if feet {
		return true
	}
	_, below := s.awaitSecs[s.awaitFeet-1]
	return below
}

// withFirstServer puts the server named first at the front of order: moved there when order has
// it, added when it is one of the network's servers that order leaves out (try lists only where
// players go by default) and takes protocol id. Unknown, or not taking id: order as it is.
func (n *Network) withFirstServer(order []ServerConfig, first string, id int32) []ServerConfig {
	if first == "" {
		return order
	}
	for _, s := range order {
		if strings.EqualFold(s.Name, first) {
			return firstServerFirst(order, first)
		}
	}
	if s := n.conf().server(first); s != nil && s.Accepts(id) {
		return append([]ServerConfig{*s}, order...)
	}
	return order
}

// firstServerFirst moves the server named first to the front of order, if it is there.
func firstServerFirst(order []ServerConfig, first string) []ServerConfig {
	for i, s := range order {
		if first != "" && strings.EqualFold(s.Name, first) {
			out := append([]ServerConfig{s}, order[:i]...)
			return append(out, order[i+1:]...)
		}
	}
	return order
}

// serverNames lists the servers' names, for the logs.
func serverNames(servers []ServerConfig) []string {
	out := make([]string, len(servers))
	for i, s := range servers {
		out[i] = s.Name
	}
	return out
}

// packsOutdated reports whether moving to server needs new resource packs first: the client got
// server's packs at its login (every server's but on-join ones it did not join for), and the server
// has changed them since (packsChanged). Without them the player would play the server with the old
// packs, so they join again on the way there instead.
func (s *switchSession) packsOutdated(server ServerConfig) bool {
	if server.NoPacks || server.PacksOnJoin && !variantHas(s.packsFor, server.Name) {
		return false
	}
	return s.packsChanged(server.Name)
}

// debugSent logs packets Beacon writes to a side (dir to-client or to-server) when packet logging
// asks for them (the sent filter).
func (s *switchSession) debugSent(dir string, pks [][]byte) {
	if d := debugActive.Load(); d == nil || !d.sent {
		return
	}
	for _, raw := range pks {
		if id, payload, err := splitPacket(raw); err == nil {
			s.debugPacket(dir, headerValue(raw), id, payload)
		}
	}
}
