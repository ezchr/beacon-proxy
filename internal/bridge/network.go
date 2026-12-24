package bridge

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/ezchr/beacon-proxy/internal/atomicfile"
	"hash/fnv"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/proxy"
	"github.com/sandertv/gophertunnel/minecraft/nbt"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// A Network is a set of backend servers the relay moves players between without them leaving the
// world (and its Friends-tab session): the relay stays connected to the player and swaps the server
// behind them, the way WaterdogPE does for Bedrock networks. See switchsession.go for the session
// and transfer.go for the move itself.
//
// The servers may differ in custom content. A Bedrock client takes resource packs, custom blocks,
// items, entity identifiers and experiments only once, at its first join, so the relay gives every
// player the union of all servers' content and renumbers per server where needed (rewrite.go). That
// union comes from what each server sent the last time anyone joined it, kept on disk (Dir), and the
// resource packs are downloaded from each server once and served by the relay itself.
type Network struct {
	// packGen counts the changes to the servers' resource packs: a client logged in before the
	// last one has old packs. Changes to a resource-packs = "on-join" server's packs count in
	// onJoinGen instead (lower-case name -> *atomic.Uint64): only its own players have them.
	packGen   atomic.Uint64
	onJoinGen sync.Map
	// contentGen counts the changes to what the union is built from (servers' content, packs).
	// With the live config it keys unions, the unions every join shares by variant (the on-join
	// server whose packs it holds, lower case; "" for none). n.mu guards both.
	contentGen uint64
	// shared holds one copy of each value in the servers' block and item definitions (sharecontent.go).
	shared map[[16]byte]any
	unions map[string]cachedUnion
	// seen is what record last stored or found per server packet, palettes the block palettes of
	// servers' block lists with their maps to a union palette. n.mu guards both.
	seen     map[string]seenContent
	palettes map[paletteKey]serverPalette
	// paletteBuilds are the palettes being built, shared by every player who needs one (n.mu).
	paletteBuilds map[paletteKey]*paletteBuild
	// SendBatch is how many players a /send of several moves at once (default 4, BEACON_SEND_BATCH).
	SendBatch int
	// rejoinTo holds, by XUID, the server a player was moving to when sent to join again for new
	// resource packs (switchSession.record): they land there when they are back, not on the default.
	rejoinTo sync.Map // xuid -> rejoinTarget

	// Servers in order; Default is where players join. Each needs a relay-mode door (a backend that
	// accepts the relay's re-signed logins).
	Servers []ServerConfig
	Default string
	// Try is the order players join in, falling back to the next server when one can't be joined
	// (default: Default only). ForcedHosts gives an address players type its own order.
	Try         []string
	ForcedHosts map[string][]string
	// ForwardingSecret, when set, signs a Beacon forwarding claim into every backend login.
	ForwardingSecret []byte
	// The key logins to forwarding = "endstone" servers are signed with, loaded at first use.
	// Dir holds the per-server content cache and downloaded packs.
	Dir string
	// Identity mints NetherNet client identities for NetherNet servers.
	Identity func(ctx context.Context) (*nethernet.Identity, error)
	// Admins may use /broadcast. Listing switches the Friends-tab listing; nil disables /broadcast.
	Admins  map[string]bool
	Listing Listing
	Log     *slog.Logger
	// RejoinAddress (host:port) is where a player is transferred to join again when a server's
	// content changed during their join or move, so they play with the new content; "" asks them
	// to join again instead.
	RejoinAddress string

	// live is what Reload can change while players are on: Servers, Try, ForcedHosts, Admins.
	live atomic.Pointer[liveConfig]

	mu      sync.Mutex
	content map[string]*serverContent
	packs   map[string]*cachedPack // uuid_version -> pack
	// served holds the packs served under a version of their own (packversion.go), by the key
	// clients ask for: uuid_<served version>.
	served map[string]*cachedPack
	// firstPack is the sha256 (hex) of the first content seen of each uuid_version (packversion.go).
	firstPack map[string]string
	// servedVer is which version each changed content of a uuid_version is served under
	// (packs/served.json, packversion.go).
	servedVer map[string]map[string]string
	sessions  sync.Map // xuid -> *switchSession
	fetching  map[string]bool
	// refreshed is when each server's packs were last read (refresh), for refreshIfOld.
	refreshed map[string]time.Time
	// requestMode: servers seen sending chunks in sub-chunk request mode (server name -> true).
	// Geyser never does, Dragonfly does; a client must not request sub-chunks from a server that
	// doesn't use them (Geyser kicks it: "unused packet SubChunkRequestPacket").
	requestMode sync.Map
}

// usesRequestMode reports whether a server was seen sending chunks in sub-chunk request mode.
func (n *Network) usesRequestMode(server string) bool {
	v, ok := n.requestMode.Load(server)
	return ok && v.(bool)
}

// Listing is the Friends-tab listing switch (the broadcast), owned by the main package.
type Listing interface {
	On() bool
	Set(on bool) error
	// Worlds is every world's name, the main one first; WorldOn and SetWorld are one world's.
	Worlds() []string
	WorldOn(name string) bool
	SetWorld(name string, on bool) error
}

// ServerConfig is one server of a Network.
type ServerConfig struct {
	Name string `json:"name"`
	// Address is a NetherNet signaling URL (http://127.0.0.1:19133) or, with Transport "raknet", a
	// RakNet host:port.
	Address   string `json:"address"`
	Transport string `json:"transport,omitempty"`
	// Protocols lists the client protocol versions the server takes, for example [2193] for one
	// still on 1.26.50. Empty: every version the relay serves (proxy.SupportedProtocols).
	Protocols []int32 `json:"protocols,omitempty"`
	// Native lists the newer versions the server speaks itself. A player of any other version the
	// server takes logs in with the relay's own and the relay translates their packets,
	// so a server takes players of a version it does not speak.
	Native []int32 `json:"native,omitempty"`
	// Hold (hold in beacon.toml) keeps the server's players on Beacon for up to this long when the
	// server goes down (a restart or a crash) and puts them back on it once it is up again, with no
	// move to another server (hold.go). 0: they are moved to another server at once.
	Hold time.Duration `json:"hold,omitempty"`
	// HoldMessage (hold-message) is the title held players see; empty: defaultHoldMessage.
	HoldMessage string `json:"hold_message,omitempty"`
	// HoldReasons (hold-reasons) are more kick messages (parts of them, any case) that mean the
	// server is going down, besides holdRestartWords.
	HoldReasons []string `json:"hold_reasons,omitempty"`
	// NoPacks keeps the server's resource packs out of what players get (resource-packs = false in
	// beacon.toml): its blocks and items still join the union, drawn by the other servers' packs.
	NoPacks bool `json:"no_packs,omitempty"`
	// PacksOnJoin (resource-packs = "on-join" in beacon.toml) keeps the server's resource packs out
	// of what players get at their join, unless they join to go to this server: a player moving
	// there without them joins again (transferred to RejoinAddress) to download them. Its custom
	// blocks, items and entities stay out with the packs: a player gets them at the join that is
	// for this server, so what one such server has (or gets wrong) changes nothing on the others.
	PacksOnJoin bool `json:"packs_on_join,omitempty"`
	// Forwarding "endstone" (ForwardingEndstone) signs logins to the server for Endstone 0.12's
	// [proxies.endgate], which gives it the player's real XUID and address with no plugin.
	Forwarding string `json:"forwarding,omitempty"`
	// NoEncryption and NoCompression (encryption = false, compression = false in beacon.toml) ask a
	// server reached over TCP not to encrypt or compress the link: on one that never leaves the machine
	// both only cost CPU on each end. Only Dragonfly's TCP listener (through gophertunnel) grants them.
	NoEncryption  bool `json:"no_encryption,omitempty"`
	NoCompression bool `json:"no_compression,omitempty"`
	// JavaNative (java-native = true) marks a server that speaks Java Edition itself: plugins that
	// bring Java players in leave it alone.
	JavaNative bool `json:"java_native,omitempty"`
	// JavaAddress (java-address = "host:port") is where Java players reach a java-native server:
	// a plugin moving a Java player there (/server, /send) transfers them to it.
	JavaAddress string `json:"java_address,omitempty"`
	// Allowed (allowed = ["xuid", ...] in beacon.toml) are the only players who may join the server;
	// empty: anyone.
	Allowed []string `json:"allowed,omitempty"`
	// ClientSideGeneration (client-side-generation = true in beacon.toml) lets the players who join
	// Beacon to go to this server build its far chunks themselves, for a BDS server with
	// client-side-chunk-generation-enabled. Every other login to it (a move from another server)
	// says the client can't, and gets all its chunks. See clientgen.go.
	ClientSideGeneration bool `json:"client_side_generation,omitempty"`
	// KeepPlayerPacks (keep-player-packs = true in beacon.toml) keeps the players' own global
	// resource packs on, under this server's packs: the stack is sent with texture_pack_required =
	// false for this server's packs. Whether the server's packs must be downloaded does not change.
	// It applies where the server's packs go: to every join for a server whose packs everyone gets,
	// to the joins for it for a resource-packs = "on-join" server.
	KeepPlayerPacks bool `json:"keep_player_packs,omitempty"`
}

// Allows reports whether the player of xuid may join the server.
func (s ServerConfig) Allows(xuid string) bool {
	return len(s.Allowed) == 0 || slices.Contains(s.Allowed, xuid)
}

// backendProtocol is the version a player of protocol id logs in to the server with.
func (s ServerConfig) backendProtocol(id int32) int32 {
	if slices.Contains(s.Native, id) {
		return id
	}
	return protocol.CurrentProtocol
}

// Accepts reports whether the server takes players of protocol version id.
func (s ServerConfig) Accepts(id int32) bool {
	return proxy.Supported(id) && (len(s.Protocols) == 0 || slices.Contains(s.Protocols, id))
}

// versionMessage tells a player of protocol id that the server does not take their version.
func (s ServerConfig) versionMessage(id int32) string {
	name := s.Name
	if name != "" {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	return fmt.Sprintf("%s doesn't support %s yet.", name, proxy.VersionName(id))
}

// probeProtocol is the version the relay's own probes log in with: its own, unless the server
// does not take it.
func (s ServerConfig) probeProtocol() int32 {
	if s.Accepts(protocol.CurrentProtocol) {
		return protocol.CurrentProtocol
	}
	for _, id := range s.Protocols {
		if proxy.Supported(id) {
			return id
		}
	}
	return protocol.CurrentProtocol
}

// serverFor is the server a player of protocol id joins: the default one, or else the first
// other one that takes their version.
func (n *Network) serverFor(id int32) (ServerConfig, bool) {
	for _, s := range n.orderedServers() {
		if s.Accepts(id) {
			return s, true
		}
	}
	return ServerConfig{}, false
}

// serverContent is what a server sent at its last join: what the union is built from.
type serverContent struct {
	StartGame *packet.StartGame
	Items     *packet.ItemRegistry
	Actors    *packet.AvailableActorIdentifiers
	Biomes    *packet.BiomeDefinitionList
	PacksInfo *packet.ResourcePacksInfo
	PackStack *packet.ResourcePackStack
}

type cachedPack struct {
	info protocol.TexturePackInfo
	// data is what clients get: the server's zip, or that with served written into its manifest.
	// With a data folder it is nil and the bytes are in f (size of them): a pack is read chunk by
	// chunk as clients ask for it instead of every server's packs being held in memory (Beacon
	// sat at 700 MB with nobody on, 1.3 GB at its peak, 2026-12-08). The operating system's file
	// cache keeps a pack many players download in memory anyway, and frees it when it is needed.
	data []byte
	f    *os.File
	size int
	hash []byte // sha256 of data
	// srv is the sha256 of the server's own zip, served the version clients are told when it is not
	// the server's (a pack changed under the same version: packversion.go).
	srv    [32]byte
	served string
}

// contentFiles names the cached packets of a server, in Dir/<server>/.
var contentFiles = map[uint32]string{
	packet.IDStartGame:                 "start_game.bin",
	packet.IDItemRegistry:              "item_registry.bin",
	packet.IDAvailableActorIdentifiers: "actor_identifiers.bin",
	packet.IDBiomeDefinitionList:       "biome_definitions.bin",
	packet.IDResourcePacksInfo:         "resource_packs_info.bin",
	packet.IDResourcePackStack:         "resource_pack_stack.bin",
}

// savedContent is what the server sent in an earlier run. A server added while Beacon runs needs it
// too: record leaves out what is on disk already, so it would never get into memory.
func (n *Network) savedContent(server string) *serverContent {
	c := &serverContent{}
	for id, file := range contentFiles {
		if b, err := os.ReadFile(filepath.Join(n.Dir, server, file)); err == nil {
			c.set(id, b)
		}
	}
	n.shareContent(c)
	return c
}

// Init loads the cache. Call once before serving.
func (n *Network) Init() error {
	if n.Log == nil {
		n.Log = slog.Default()
	}
	n.content = map[string]*serverContent{}
	n.packs = map[string]*cachedPack{}
	n.served = map[string]*cachedPack{}
	n.fetching = map[string]bool{}
	try := n.Try
	if len(try) == 0 {
		try = []string{n.Default}
	}
	if err := n.setLive(n.Servers, try, n.ForcedHosts, n.Admins); err != nil {
		return err
	}
	for _, s := range n.Servers {
		c := n.savedContent(s.Name)
		n.content[s.Name] = c
	}
	entries, _ := os.ReadDir(filepath.Join(n.Dir, "packs"))
	for _, e := range entries {
		key, ok := strings.CutSuffix(e.Name(), ".zip")
		if !ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(n.Dir, "packs", e.Name()))
		if err != nil {
			continue
		}
		n.mu.Lock()
		n.storePack(key, data)
		n.mu.Unlock()
	}
	return nil
}

func (n *Network) server(name string) *ServerConfig {
	return n.conf().server(name)
}

// liveConfig is the part of the network Reload can change. It is replaced whole, never modified.
type liveConfig struct {
	servers []ServerConfig
	try     []string
	forced  map[string][]string // lower-case host -> join order
	admins  map[string]bool
}

func (c *liveConfig) server(name string) *ServerConfig {
	for i := range c.servers {
		if strings.EqualFold(c.servers[i].Name, name) {
			return &c.servers[i]
		}
	}
	return nil
}

func (n *Network) conf() *liveConfig {
	if c := n.live.Load(); c != nil {
		return c
	}
	// Before Init (as in tests): the fields as they are.
	try := n.Try
	if len(try) == 0 && n.Default != "" {
		try = []string{n.Default}
	}
	if len(try) == 0 && len(n.Servers) > 0 {
		try = []string{n.Servers[0].Name}
	}
	n.live.CompareAndSwap(nil, &liveConfig{servers: n.Servers, try: try, forced: map[string][]string{}, admins: n.Admins})
	return n.live.Load()
}

func (n *Network) setLive(servers []ServerConfig, try []string, forced map[string][]string, admins map[string]bool) error {
	c := &liveConfig{servers: servers, try: try, forced: map[string][]string{}, admins: admins}
	if len(try) == 0 {
		return errors.New("try names no server")
	}
	for _, name := range try {
		if c.server(name) == nil {
			return fmt.Errorf("try names %q, which is not a server", name)
		}
	}
	for host, order := range forced {
		for _, name := range order {
			if c.server(name) == nil {
				return fmt.Errorf("forced host %q names %q, which is not a server", host, name)
			}
		}
		c.forced[strings.ToLower(host)] = order
	}
	n.live.Store(c)
	return nil
}

// DefaultServer is the first server players join.
func (n *Network) DefaultServer() string { return n.conf().try[0] }

// IsAdmin reports whether a gamertag (any case) or XUID is one of the admins.
func (n *Network) IsAdmin(xuid, name string) bool {
	// By XUID only: a gamertag can be renamed, and taken by someone else.
	if isJavaKey(xuid) {
		return n.moderation().javaRole(xuid) == "admin" // a Java proxy's admin (moderation_java.go)
	}
	return xuid != "" && (n.conf().admins[xuid] || n.moderation().isExtraAdmin(xuid))
}

// configAdmins lists the admins of beacon.toml.
func (n *Network) configAdmins() []string {
	var out []string
	for a := range n.conf().admins {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// joinOrder is the servers a player of protocol id tries to join, in order: the forced host's
// order when the address they typed (typed, as the client sends it) has one, else Try. Servers that
// don't take their version are left out; if none is left, any server that does.
func (n *Network) joinOrder(id int32, typed string) []ServerConfig {
	c := n.conf()
	order := c.try
	if host := hostOf(typed); host != "" {
		if o, ok := c.forced[host]; ok {
			order = o
		}
	}
	var out []ServerConfig
	for _, name := range order {
		if s := c.server(name); s != nil && s.Accepts(id) {
			out = append(out, *s)
		}
	}
	if len(out) == 0 {
		if s, ok := n.serverFor(id); ok {
			out = append(out, s)
		}
	}
	return out
}

// hostOf is the lower-case host name in an address a client sends ("https://play.example.com:19132").
func hostOf(addr string) string {
	addr = strings.TrimSpace(addr)
	if i := strings.Index(addr, "://"); i >= 0 {
		addr = addr[i+3:]
	}
	addr, _, _ = strings.Cut(addr, "/")
	if h, _, err := net.SplitHostPort(addr); err == nil {
		addr = h
	}
	return strings.ToLower(strings.Trim(addr, "[]"))
}

// Reload replaces the servers, join order, forced hosts and admins while players are on. Players
// stay where they are; joins and /server use the new lists. A new server's content is learned in
// the background, as at start.
func (n *Network) Reload(servers []ServerConfig, try []string, forced map[string][]string, admins map[string]bool) error {
	if err := n.setLive(servers, try, forced, admins); err != nil {
		return err
	}
	for _, s := range servers {
		n.mu.Lock()
		_, known := n.content[s.Name]
		if !known {
			n.content[s.Name] = n.savedContent(s.Name)
			n.contentGen++
		}
		n.mu.Unlock()
		if !known {
			go func(name string) {
				if err := n.learn(name); err != nil {
					n.Log.Warn("network: could not learn a reloaded server's content yet", "server", name, "err", err)
				}
			}(s.Name)
		}
	}
	return nil
}

// set decodes and keeps a cached packet payload.
func (c *serverContent) set(id uint32, payload []byte) {
	var pk packet.Packet
	switch id {
	case packet.IDStartGame:
		pk = &packet.StartGame{}
	case packet.IDItemRegistry:
		pk = &packet.ItemRegistry{}
	case packet.IDAvailableActorIdentifiers:
		pk = &packet.AvailableActorIdentifiers{}
	case packet.IDBiomeDefinitionList:
		pk = &packet.BiomeDefinitionList{}
	case packet.IDResourcePacksInfo:
		pk = &packet.ResourcePacksInfo{}
	case packet.IDResourcePackStack:
		pk = &packet.ResourcePackStack{}
	default:
		return
	}
	if decodeInto(pk, payload) != nil {
		return
	}
	switch pk := pk.(type) {
	case *packet.StartGame:
		c.StartGame = pk
	case *packet.ItemRegistry:
		c.Items = pk
	case *packet.AvailableActorIdentifiers:
		c.Actors = pk
	case *packet.BiomeDefinitionList:
		c.Biomes = pk
	case *packet.ResourcePacksInfo:
		c.PacksInfo = pk
	case *packet.ResourcePackStack:
		c.PackStack = pk
	}
}

// record keeps what a server just sent at a join, on disk too when it changed, and starts fetching
// resource packs the relay does not have yet. It reports whether the content changed.
func (n *Network) record(server string, id uint32, payload []byte) bool {
	file, ok := contentFiles[id]
	if !ok {
		return false
	}
	path := filepath.Join(n.Dir, server, file)
	if n.unchanged(server+"/"+file, path, id, payload) {
		return false
	}
	n.mu.Lock()
	c := n.content[server]
	if c == nil {
		c = &serverContent{}
		n.content[server] = c
	}
	c.set(id, payload)
	n.shareContent(c)
	n.contentGen++
	var badTraits map[string]int
	if id == packet.IDStartGame && c.StartGame != nil {
		badTraits = UnknownBlockTraits(c.StartGame.Blocks)
	}
	n.mu.Unlock()
	for trait, blocks := range badTraits {
		n.Log.Warn("network: this server has custom blocks with a trait state the relay cannot number: blocks will look wrong, on every server for players who have its blocks. Update Beacon, or take the blocks or the server out",
			"server", server, "trait", trait, "blocks", blocks)
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		n.Log.Warn("network: could not cache server content", "server", server, "file", file, "err", err)
	} else {
		n.Log.Debug("network: server content changed, cached for the next joins", "server", server, "file", file)
	}
	// A server whose packs players never get (resource-packs = false) changes nothing a client has:
	// no rejoin to download them, and no download.
	sc := n.server(server)
	if sc != nil && sc.NoPacks {
		return true
	}
	if id == packet.IDResourcePacksInfo || id == packet.IDResourcePackStack {
		if sc != nil && sc.PacksOnJoin {
			n.onJoinGenOf(server).Add(1) // only the clients that have its packs have old ones
		} else {
			n.packGen.Add(1)
		}
	}
	if id == packet.IDResourcePacksInfo {
		n.startFetch(server)
	}
	return true
}

// onJoinGenOf is the counter of an on-join server's pack changes.
func (n *Network) onJoinGenOf(server string) *atomic.Uint64 {
	v, _ := n.onJoinGen.LoadOrStore(strings.ToLower(server), new(atomic.Uint64))
	return v.(*atomic.Uint64)
}

// packGenFor is the pack generation of a client that has the packs of the on-join server packsFor
// ("" for none) besides every other server's: it changes when any of those packs change.
func (n *Network) packGenFor(packsFor string) uint64 {
	g := n.packGen.Load()
	for _, v := range variantNames(packsFor) {
		g += n.onJoinGenOf(v).Load()
	}
	return g
}

// unionVariant is the variant of the union a login headed to server gets: the server's name (lower
// case) when it is a resource-packs = "on-join" server, "" (no on-join server's packs) otherwise.
func (n *Network) unionVariant(server string) string {
	if sc := n.server(server); sc != nil && sc.PacksOnJoin && !sc.NoPacks {
		return strings.ToLower(sc.Name)
	}
	return ""
}

// packRejoinNeeded reports whether a client with the packs of the on-join server have ("" for none)
// has to join again before it can play on server: server keeps its packs for the players joining to
// go there, this client does not have them, and the relay has them to give.
func (n *Network) packRejoinNeeded(server ServerConfig, have string) bool {
	if !server.PacksOnJoin || server.NoPacks || variantHas(have, server.Name) {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.content[server.Name]
	if c == nil {
		return false // nothing known of it yet: joining again would give the client nothing
	}
	if c.StartGame != nil && len(c.StartGame.Blocks) > 0 {
		return true // its custom blocks come with the join for it, like its packs
	}
	if c.Items != nil {
		for _, it := range c.Items.Items {
			if !strings.HasPrefix(it.Name, "minecraft:") {
				return true // so do its custom items: the client has no number for them yet
			}
		}
	}
	if c.PacksInfo == nil {
		return false
	}
	for _, t := range c.PacksInfo.TexturePacks {
		if n.packs[t.UUID.String()+"_"+t.Version] != nil {
			return true
		}
	}
	return false
}

// union is the content a joining client gets: every server's, the default server's first.
type union struct {
	packsInfo *packet.ResourcePacksInfo
	packStack *packet.ResourcePackStack
	blocks    []protocol.BlockEntry
	palette   *blockPalette
	items     *packet.ItemRegistry
	actors    *packet.AvailableActorIdentifiers
	exps      []protocol.ExperimentData
	// rewind is the largest movement rewind history any server asks for: every client gets it at
	// its first join, so a server needing one (BDS) works after a move from one that does not.
	rewind  int32
	missing []string // servers with nothing cached yet
}

func (n *Network) orderedServers() []ServerConfig {
	c := n.conf()
	out := []ServerConfig{*c.server(c.try[0])}
	for _, s := range c.servers {
		if !strings.EqualFold(s.Name, c.try[0]) {
			out = append(out, s)
		}
	}
	return out
}

// seenContent is a cached server packet: the hash of its bytes and its fingerprint.
type seenContent struct {
	sum   [32]byte
	print string
}

// unchanged reports whether payload holds the content cached at path. The last content is kept in
// memory, so a join with the same bytes costs a hash, and one with the same content in another
// order (NBT maps) one decode.
func (n *Network) unchanged(key, path string, id uint32, payload []byte) bool {
	sum := sha256.Sum256(payload)
	n.mu.Lock()
	seen, ok := n.seen[key]
	n.mu.Unlock()
	if ok && seen.sum == sum {
		return true
	}
	if !ok {
		old, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		seen = seenContent{sum: sha256.Sum256(old), print: fingerprint(id, old)}
		if seen.sum == sum {
			n.setSeen(key, seen)
			return true
		}
	}
	print := fingerprint(id, payload)
	n.setSeen(key, seenContent{sum: sum, print: print})
	return print == seen.print
}

func (n *Network) setSeen(key string, c seenContent) {
	n.mu.Lock()
	if n.seen == nil {
		n.seen = map[string]seenContent{}
	}
	n.seen[key] = c
	n.mu.Unlock()
}

// paletteKey names a server's block list and the union palette its map goes to.
type paletteKey struct {
	blocks uint64
	union  weak.Pointer[blockPalette] // weak: a union no player has any more goes, and its entries with it
	hashed bool
}

type serverPalette struct {
	bp *blockPalette
	bm *blockMap // nil when the palettes are the same
}

// serverPalette returns the palette of a server's StartGame block list and its map to the union
// palette, built once for every player with the same blocks and union (both are only read).
func (n *Network) serverPalette(blocks []protocol.BlockEntry, union *blockPalette, hashed bool) (*blockPalette, *blockMap, error) {
	key := paletteKey{blocksKey(blocks), weak.Make(union), hashed}
	n.mu.Lock()
	if p, ok := n.palettes[key]; ok {
		n.mu.Unlock()
		return p.bp, p.bm, nil
	}
	if b := n.paletteBuilds[key]; b != nil {
		n.mu.Unlock()
		<-b.done
		return b.bp, b.bm, b.err
	}
	b := &paletteBuild{done: make(chan struct{}), err: errors.New("palette build failed")}
	if n.paletteBuilds == nil {
		n.paletteBuilds = map[paletteKey]*paletteBuild{}
	}
	n.paletteBuilds[key] = b
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.paletteBuilds, key)
		if b.err == nil {
			if n.palettes == nil || len(n.palettes) >= 32 {
				n.palettes = map[paletteKey]serverPalette{}
			}
			for k := range n.palettes {
				if k.union.Value() == nil {
					delete(n.palettes, k)
				}
			}
			n.palettes[key] = serverPalette{b.bp, b.bm}
		}
		n.mu.Unlock()
		close(b.done)
	}()
	b.bp, b.bm, b.err = buildServerPalette(blocks, union, hashed)
	return b.bp, b.bm, b.err
}

// paletteBuild is a server palette being built; done closes when bp, bm and err are set.
type paletteBuild struct {
	done chan struct{}
	bp   *blockPalette
	bm   *blockMap
	err  error
}

// paletteBuildHook, if set, runs at the start of each palette build (tests).
var paletteBuildHook func()

// buildServerPalette builds a server palette and its map to the union palette.
func buildServerPalette(blocks []protocol.BlockEntry, union *blockPalette, hashed bool) (*blockPalette, *blockMap, error) {
	if paletteBuildHook != nil {
		paletteBuildHook()
	}
	newPalette := newBlockPalette
	if hashed {
		newPalette = newHashedBlockPalette
	}
	bp, err := newPalette(blocks)
	if err != nil {
		return nil, nil, err
	}
	var bm *blockMap
	if hashed || !bp.sameAs(union) {
		bm = newBlockMap(bp, union)
	}
	// Only its custom blocks' names are asked for from here on: the states and their index are
	// several MB for each server and union.
	return &blockPalette{custom: bp.custom, vanilla: bp.vanilla}, bm, nil
}

// blocksKey hashes a block list, names and properties (fmt prints maps sorted).
func blocksKey(blocks []protocol.BlockEntry) uint64 {
	h := fnv.New64a()
	var buf []byte
	for _, b := range blocks {
		buf = append(buf[:0], b.Name...)
		buf = append(buf, 0)
		buf = appendKeyValue(buf, b.Properties)
		buf = append(buf, 0)
		_, _ = h.Write(buf)
	}
	return h.Sum64()
}

// appendKeyValue appends v, a block property value as NBT decodes it, in a form that tells
// different values apart: map keys sorted, every value tagged with its type. It replaces
// fmt's %v, which cost a large share of Beacon's CPU on every join.
func appendKeyValue(buf []byte, v any) []byte {
	switch v := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf = append(buf, '{')
		for _, k := range keys {
			buf = append(buf, k...)
			buf = append(buf, ':')
			buf = appendKeyValue(buf, v[k])
			buf = append(buf, ',')
		}
		return append(buf, '}')
	case string:
		buf = append(buf, 's')
		buf = append(buf, v...)
		return append(buf, 0)
	case int32:
		return strconv.AppendInt(append(buf, 'i'), int64(v), 10)
	case uint8:
		return strconv.AppendInt(append(buf, 'b'), int64(v), 10)
	case int16:
		return strconv.AppendInt(append(buf, 'h'), int64(v), 10)
	case int64:
		return strconv.AppendInt(append(buf, 'l'), v, 10)
	case bool:
		return strconv.AppendBool(append(buf, 'z'), v)
	default:
		return fmt.Appendf(append(buf, '?'), "%T:%v", v, v)
	}
}

// unionKey is what a built union depends on.
type unionKey struct {
	gen  uint64
	conf *liveConfig
}

// Learned reports whether Beacon has read a server's content (blocks, items), which it needs before
// players can join it.
func (n *Network) Learned(server string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.content[server]
	return c != nil && c.StartGame != nil
}

// cachedUnion is a built union with what it was built from.
type cachedUnion struct {
	key unionKey
	u   *union
}

// buildUnion returns the union of variant (unionVariant: the on-join server whose packs it holds,
// "" for none), built again only when the servers' content, the packs or the server list changed:
// every player of a variant shares one (it is only read).
func (n *Network) buildUnion(variant string) (*union, error) {
	variant = n.normVariant(variant)
	n.mu.Lock()
	defer n.mu.Unlock()
	key := unionKey{n.contentGen, n.conf()}
	if c, ok := n.unions[variant]; ok && c.key == key {
		return c.u, nil
	}
	u, err := n.makeUnion(variant)
	if err == nil {
		if n.unions == nil {
			n.unions = map[string]cachedUnion{}
		}
		for v, c := range n.unions {
			if c.key != key {
				delete(n.unions, v) // built from old content: never used again
			}
		}
		n.unions[variant] = cachedUnion{key, u}
	}
	return u, err
}

// makeUnion builds the union of variant: every server's packs but those of resource-packs = false
// servers and of on-join servers other than variant. n.mu held.
func (n *Network) makeUnion(variant string) (*union, error) {
	u := &union{
		packsInfo: &packet.ResourcePacksInfo{},
		packStack: &packet.ResourcePackStack{BaseGameVersion: "*"},
		items:     &packet.ItemRegistry{},
	}
	seenPack := map[string]bool{}
	listed := map[string]string{}   // uuid -> the version packsInfo lists
	seenFrom := map[string]string{} // uuid -> the server whose copy packsInfo lists
	disablePlayerPacks := false
	seenStack := map[string]bool{}
	seenBlock := map[string]bool{}
	seenExp := map[string]bool{}
	itemByName := map[string]bool{}
	itemByID := map[int16]string{}
	// blockServer is the place in the server order of the server each of u.blocks came from, and
	// legacyItem the items numbered below 0 on their server (BDS's add-on block items: 255 - the
	// block's id), which follow their block's union number (blockids.go).
	var blockServer []int
	legacyItem := map[string]bool{}
	// blocklessItem is where an item sits in u.items that its server sent without a block of the
	// same name (pvp's geyser_custom:player_skull_* heads).
	blocklessItem := map[string]int{}
	actorSeen := map[string]bool{}
	var actors []any
	// nextItemID is the first number no server uses: an item whose number another server's item
	// already has gets one, and players' items are renumbered by name per server.
	var nextItemID int16
	for _, s := range n.orderedServers() {
		if c := n.content[s.Name]; c != nil && c.Items != nil {
			for _, it := range c.Items.Items {
				if it.RuntimeID >= nextItemID {
					nextItemID = it.RuntimeID + 1
				}
			}
		}
	}
	for i, s := range n.orderedServers() {
		c := n.content[s.Name]
		if c == nil || c.StartGame == nil {
			u.missing = append(u.missing, s.Name)
			continue
		}
		if r := c.StartGame.PlayerMovementSettings.RewindHistorySize; r > u.rewind {
			u.rewind = r
		}
		packs := !s.NoPacks && (!s.PacksOnJoin || variantHas(variant, s.Name))
		if p := c.PacksInfo; p != nil && packs {
			u.packsInfo.HasScripts = u.packsInfo.HasScripts || p.HasScripts
			u.packsInfo.HasAddons = u.packsInfo.HasAddons || p.HasAddons
			for _, t := range p.TexturePacks {
				key := t.UUID.String() + "_" + t.Version
				if seenPack[t.UUID.String()] {
					continue
				}
				if n.packs[key] == nil {
					n.Log.Warn("network: a resource pack is not downloaded yet, players joining now go without it", "server", s.Name, "pack", key)
					continue
				}
				seenPack[t.UUID.String()] = true
				t.DownloadURL = ""
				// BDS lists a pack with the size of its unpacked folder; the client shows that
				// in the download prompt. Beacon sends the zip, so show what is downloaded.
				t.Size = uint64(n.packs[key].length())
				if v := n.packs[key].served; v != "" {
					t.Version = v // changed under the same version: packversion.go
				}
				listed[t.UUID.String()] = t.Version
				seenFrom[t.UUID.String()] = s.Name
				u.packsInfo.TexturePacks = append(u.packsInfo.TexturePacks, t)
			}
			// The stack's flag turns the player's own global packs off; keep-player-packs keeps
			// them on, under this server's packs (the download is still required as it was). Only
			// a server whose packs are in the union counts: one that requires packs but has none
			// (or whose packs another server already gives) requires nothing and turns nothing off.
			gives := slices.ContainsFunc(p.TexturePacks, func(t protocol.TexturePackInfo) bool {
				return seenFrom[t.UUID.String()] == s.Name
			})
			if p.ResourcePackRequired && gives {
				u.packsInfo.ResourcePackRequired = true // the download dialog: download and join, or leave
				disablePlayerPacks = disablePlayerPacks || !s.KeepPlayerPacks
			}
		}
		if c.PackStack == nil && c.PacksInfo != nil && packs {
			// The stack (which downloaded packs the client applies) isn't known yet, for example
			// after the cache was cleared: apply every pack the server lists, or the client
			// downloads them and shows none.
			for _, t := range c.PacksInfo.TexturePacks {
				id := t.UUID.String()
				if !seenStack[id] && seenPack[id] {
					seenStack[id] = true
					u.packStack.TexturePacks = append(u.packStack.TexturePacks, protocol.StackResourcePack{UUID: id, Version: listed[id]})
				}
			}
		}
		if st := c.PackStack; st != nil && packs {
			if i == 0 && st.BaseGameVersion != "" {
				u.packStack.BaseGameVersion = st.BaseGameVersion
			}
			for _, t := range st.TexturePacks {
				if !seenStack[t.UUID] && (seenPack[t.UUID] || !isServerPack(c, t.UUID)) {
					seenStack[t.UUID] = true
					if v, ok := listed[t.UUID]; ok {
						// The version the client is given, whatever this stack says: a stack
						// read at another time than the list, or another server's version of
						// the pack, would name a pack the client never got.
						t.Version = v
					}
					u.packStack.TexturePacks = append(u.packStack.TexturePacks, t)
				}
			}
		}
		// An on-join server's own content goes only to the players who joined for it (they
		// rejoin to get there, packRejoinNeeded): everyone else's block and item lists stay as
		// they are without it.
		if s.PacksOnJoin && !s.NoPacks && !variantHas(variant, s.Name) {
			continue
		}
		for _, b := range c.StartGame.Blocks {
			if !seenBlock[b.Name] {
				seenBlock[b.Name] = true
				u.blocks = append(u.blocks, b)
				blockServer = append(blockServer, i)
			}
		}
		for _, e := range c.StartGame.Experiments {
			if !seenExp[e.Name] && e.Enabled {
				seenExp[e.Name] = true
				u.exps = append(u.exps, e)
			}
		}
		if c.Items != nil {
			for _, it := range c.Items.Items {
				if itemByName[it.Name] {
					if j, ok := blocklessItem[it.Name]; ok && seenBlock[it.Name] {
						// A later server has the block too: its item is the block's own (drawn
						// and worn as the block, as Geyser's player skulls are), so the client
						// gets that definition under the first server's number.
						e := &u.items.Items[j]
						e.ComponentBased, e.Version, e.Data = it.ComponentBased, it.Version, it.Data
						delete(blocklessItem, it.Name)
					}
					continue
				}
				legacyItem[it.Name] = it.RuntimeID < 0
				if other, ok := itemByID[it.RuntimeID]; ok {
					n.Log.Info("network: two servers number different items the same, this one gets a free number",
						"server", s.Name, "item", it.Name, "id", it.RuntimeID, "other", other, "now", nextItemID)
					it.RuntimeID = nextItemID
					nextItemID++
				}
				itemByName[it.Name], itemByID[it.RuntimeID] = true, it.Name
				if seenBlock[it.Name] && !it.ComponentBased {
					// A custom block's own item: drawn as the block, as Geyser sends it, so the
					// 2D icon Dragonfly gives the Ores Plus ones (128 px pre-renders) goes. Its
					// display name stays: the pack only names these blocks by their addon ids.
					it.Data = withoutItemIcon(it.Data)
				}
				if !seenBlock[it.Name] {
					blocklessItem[it.Name] = len(u.items.Items)
				}
				u.items.Items = append(u.items.Items, it)
			}
		}
		if c.Actors != nil {
			var m map[string]any
			if nbt.NewDecoderWithEncoding(bytes.NewReader(c.Actors.SerialisedEntityIdentifiers), nbt.NetworkLittleEndian).Decode(&m) == nil {
				list, _ := m["idlist"].([]any)
				for _, e := range list {
					em, _ := e.(map[string]any)
					id, _ := em["id"].(string)
					if id != "" && !actorSeen[id] {
						actorSeen[id] = true
						actors = append(actors, e)
					}
				}
			}
		}
	}
	if len(u.missing) == len(n.conf().servers) {
		return nil, errors.New("Beacon has not reached any of its servers yet: check that they run and try again in a few seconds")
	}
	u.packStack.TexturePackRequired = disablePlayerPacks
	u.packStack.Experiments = u.exps
	u.packStack.ExperimentsPreviouslyToggled = len(u.exps) > 0
	b, err := nbtEncode(map[string]any{"idlist": actors})
	if err != nil {
		return nil, err
	}
	u.actors = &packet.AvailableActorIdentifiers{SerialisedEntityIdentifiers: b}
	ids := uniqueBlockIDs(u.blocks, blockServer) // see blockids.go
	blockItemIDs(u.items.Items, ids, legacyItem, nextItemID)
	for i := range u.items.Items {
		syncItemDataID(&u.items.Items[i])
	}
	if u.palette, err = newBlockPalette(u.blocks); err != nil {
		return nil, err
	}
	return u, nil
}

// isServerPack reports whether a stack entry is one of the server's own packs (as opposed to a
// vanilla pack the stack names).
func isServerPack(c *serverContent, id string) bool {
	if c.PacksInfo == nil {
		return false
	}
	for _, t := range c.PacksInfo.TexturePacks {
		if t.UUID.String() == id {
			return true
		}
	}
	return false
}

func nbtEncode(v any) ([]byte, error) {
	buf := bytes.NewBuffer(nil)
	err := nbt.NewEncoderWithEncoding(buf, nbt.NetworkLittleEndian).Encode(v)
	return buf.Bytes(), err
}

// dialServer opens a backend leg to a server and logs the player into it with the relay's re-signed
// copy of their identity. What follows (packs, StartGame) is the link's to handle.
//
// token is the player's own login token, which a forwarding = "endstone" server gets re-signed; ""
// for Beacon's made-up probe players.
func (n *Network) dialServer(ctx context.Context, s ServerConfig, protocolID int32, id login.IdentityData, cd login.ClientData, playerAddr, token string) (*proxy.ProxyConn, backendConn, error) {
	cfg := Config{BackendTransport: s.Transport, NetherNetIdentity: n.Identity, Log: n.Log}
	var endstone *proxy.EndstoneForwarding
	if s.Forwarding == ForwardingEndstone {
		var err error
		if endstone, cfg.NetherNetIdentity, err = n.endstoneForwarding(ctx, token, playerAddr); err != nil {
			return nil, nil, err
		}
	}
	switch strings.ToLower(s.Transport) {
	case TransportRakNet, TransportTCP:
		cfg.BackendTransport = strings.ToLower(s.Transport)
		cfg.ServerAddress = s.Address
		cfg.BackendNoEncryption, cfg.BackendNoCompression = s.NoEncryption, s.NoCompression
	default:
		cfg.BackendTransport = TransportNetherNet
		cfg.NetherNetBackendAddress = s.Address
	}
	conn, key, err := dialBackend(ctx, cfg, n.Log)
	if err != nil {
		return nil, nil, err
	}
	c := proxy.NewProxyConn(conn, false)
	if endstone != nil {
		c.SetEndstoneForwarding(endstone)
	} else if n.ForwardingSecret != nil {
		c.SetForwarding(&proxy.Forwarding{Secret: n.ForwardingSecret, Server: s.Name, PlayerAddr: playerAddr})
	}
	done := make(chan error, 1)
	go func() { done <- c.ForwardIdentity(protocolID, id, cd, key) }()
	select {
	case err = <-done:
	case <-time.After(backendDialTimeout):
		err = errors.New("login timed out")
	}
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("log in: %w", err)
	}
	return c, conn, nil
}

// fetchPacks downloads the resource packs of a server whose pack list a join just showed changed:
// new packs, and packs changed under the same version. It logs in as a made-up player who never
// gets past the pack screen (so never joins the world). n.fetching[server] was set by startFetch.
func (n *Network) fetchPacks(server string) {
	defer func() {
		n.mu.Lock()
		delete(n.fetching, server)
		n.mu.Unlock()
	}()
	if _, _, err := n.downloadPacks(server); err != nil {
		n.Log.Warn("network: could not download resource packs", "server", server, "err", err)
	}
}

// startFetch starts fetchPacks for server unless its packs are being read already.
func (n *Network) startFetch(server string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.fetching[server] {
		return
	}
	n.fetching[server] = true
	go n.fetchPacks(server)
}

// refreshIfOld refreshes server when its packs were last read longer than maxAge ago. A join or move
// to it calls this: a restart quicker than the watcher's look (serverWatchInterval) with a pack
// changed under the same version shows nowhere else, as the pack list can be the same.
func (n *Network) refreshIfOld(server string, maxAge time.Duration) {
	if s := n.server(server); s == nil || s.NoPacks {
		return
	}
	n.mu.Lock()
	last, busy := n.refreshed[server], n.fetching[server]
	n.mu.Unlock()
	if busy || time.Since(last) < maxAge {
		return
	}
	if err := n.refresh(server); err != nil {
		n.Log.Debug("network: could not read a server's resource packs", "server", server, "err", err)
	}
}

// waitFetch waits, up to max, until no download or refresh of server's packs runs.
func (n *Network) waitFetch(server string, max time.Duration) {
	for end := time.Now().Add(max); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		n.mu.Lock()
		busy := n.fetching[server]
		n.mu.Unlock()
		if !busy {
			return
		}
	}
}

// refresh reads a server's pack list at the pack screen, without joining its world, and downloads
// any new or changed pack. A changed list means the rest of its content may have changed too, so that
// is learned again, and only then does the new list count: a join in between still gets the old,
// whole content rather than the new packs with the old stack, blocks and items. The next player
// then gets the new packs at login, instead of finding out on reaching the server.
func (n *Network) refresh(server string) error {
	n.mu.Lock()
	if n.fetching[server] {
		n.mu.Unlock()
		return nil
	}
	n.fetching[server] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.fetching, server)
		n.mu.Unlock()
	}()
	changed, list, err := n.downloadPacks(server)
	if err != nil {
		return err
	}
	n.mu.Lock()
	if n.refreshed == nil {
		n.refreshed = map[string]time.Time{}
	}
	n.refreshed[server] = time.Now()
	n.mu.Unlock()
	if changed {
		n.Log.Info("network: a server has new resource packs", "server", server)
		// The server may still be closing the pack check's connection: give it a moment.
		for range 3 {
			time.Sleep(3 * time.Second)
			if err = n.learn(server); err == nil {
				return nil
			}
		}
		if list != nil {
			n.record(server, packet.IDResourcePacksInfo, list) // the packs at least
		}
		n.Log.Warn("network: could not learn a server's content (retried at the next join)", "server", server, "err", err)
	}
	return nil
}

const (
	// serverWatchInterval is how often the servers are checked for being up.
	serverWatchInterval = time.Second
	// serverRetryInterval is the pause between tries at a server still starting.
	serverRetryInterval = 5 * time.Second
	// serverRefreshInterval is how often pack lists are read anyway, for a restart too quick to
	// be seen or packs changed without one.
	serverRefreshInterval = 10 * time.Minute
)

// watchServers refreshes a server that comes back up, which is when its packs change, and every
// server now and then. It runs for as long as the relay does.
func (n *Network) watchServers() {
	up := map[string]bool{}
	lastRefresh := time.Now()
	for range time.Tick(serverWatchInterval) {
		n.pruneRejoins(time.Now())
		periodic := time.Since(lastRefresh) >= serverRefreshInterval
		if periodic {
			lastRefresh = time.Now()
		}
		for _, s := range n.conf().servers {
			now := serverUp(s)
			was, seen := up[s.Name]
			up[s.Name] = now
			if now && (periodic || seen && !was) {
				go n.refreshRetrying(s.Name)
			}
		}
	}
}

// refreshRetrying refreshes a server, trying again for a server still starting.
func (n *Network) refreshRetrying(server string) {
	var err error
	for range 6 {
		if err = n.refresh(server); err == nil {
			return
		}
		time.Sleep(serverRetryInterval)
	}
	n.Log.Warn("network: could not read a server's resource packs", "server", server, "err", err)
}

// serverUp reports whether a server answers: a ping for RakNet, its signaling port for NetherNet.
func serverUp(s ServerConfig) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if GameTransport(s.Transport) {
		_, err := pingGameServer(ctx, s.Transport, s.Address)
		return err == nil
	}
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(s.Address, "http://"), "https://"), "/")
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", host)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// FetchAllPacks reads every server's pack list and downloads its missing packs, joins each server
// the relay has nothing cached for once, to learn its content, and starts watching the servers;
// run at start.
func (n *Network) FetchAllPacks() {
	go n.watchServers()
	for _, s := range n.conf().servers {
		n.mu.Lock()
		c := n.content[s.Name]
		known := c != nil && c.StartGame != nil
		n.mu.Unlock()
		if known {
			go n.refreshRetrying(s.Name)
			continue
		}
		go func(name string) {
			if err := n.learn(name); err != nil {
				n.Log.Warn("network: could not learn a server's content (retried at the next start or join)", "server", name, "err", err)
			}
		}(name(s))
	}
}

func name(s ServerConfig) string { return s.Name }

// learn joins a server once as a made-up player ("beaconprobe") and caches what it sends, for a server
// nobody has joined through this relay yet. The made-up player is in the world for a few seconds.
func (n *Network) learn(server string) error {
	s := n.server(server)
	if s == nil {
		return fmt.Errorf("no server %q", server)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	id := login.IdentityData{XUID: learnerXUID, DisplayName: "beaconprobe", Identity: "6e327061-636b-3300-8000-000000000003"}
	c, conn, err := n.dialServer(ctx, *s, s.probeProtocol(), id, ProbeClientData("beaconprobe"), "", "")
	if err != nil {
		return err
	}
	defer conn.Close()
	sp, err := joinBackend(c, 4, 30*time.Second)
	if err != nil {
		return err
	}
	_ = c.WritePacket(&packet.SetLocalPlayerAsInitialised{EntityRuntimeID: sp.StartGame.EntityRuntimeID})
	for _, pk := range []packet.Packet{sp.PacksInfo, sp.PackStack, sp.StartGame, sp.ItemRegistry, sp.Actors, sp.Biomes} {
		if reflectNil(pk) {
			continue
		}
		if _, payload, err := splitPacket(encodePacket(pk)); err == nil {
			n.record(server, pk.ID(), payload)
		}
	}
	// Some servers send their registries after the spawn. Closing ends the wait: a read deadline
	// would not, as NetherNet connections ignore it, and the made-up player would stay in the world.
	leave := time.AfterFunc(4*time.Second, func() { _ = conn.Close() })
	defer leave.Stop()
	for {
		pks, err := c.ReadPackets()
		if err != nil {
			break
		}
		for _, raw := range pks {
			if pid, payload, err := splitPacket(raw); err == nil {
				if _, ok := contentFiles[pid]; ok && !(pid == packet.IDItemRegistry && sp.ItemRegistry != nil) {
					// (A second item list after the spawn is an update, not the registry.)
					n.record(server, pid, payload)
				}
			}
		}
	}
	n.Log.Info("network: learned a server's content", "server", server)
	return nil
}

func reflectNil(pk packet.Packet) bool {
	switch pk := pk.(type) {
	case *packet.ResourcePacksInfo:
		return pk == nil
	case *packet.ResourcePackStack:
		return pk == nil
	case *packet.StartGame:
		return pk == nil
	case *packet.ItemRegistry:
		return pk == nil
	case *packet.AvailableActorIdentifiers:
		return pk == nil
	case *packet.BiomeDefinitionList:
		return pk == nil
	}
	return pk == nil
}

// Made-up players the relay logs in as to download packs and learn a server's content. Different
// XUIDs, since both can run at once and servers refuse a second login of one player.
const (
	packFetcherXUID = "2535400000000002"
	learnerXUID     = "2535400000000003"
)

// downloadPacks logs in as far as the pack screen, reads the server's pack list and downloads the
// packs the relay does not have, and those whose content changed under the same uuid and version
// (the hash the server gives for each pack shows it, before any chunk is sent). It does not record
// the list: refresh learns it with the rest of the server's content, so no join gets the new list
// with the old stack and blocks. It reports whether the list or a pack changed, and the list.
func (n *Network) downloadPacks(server string) (changed bool, list []byte, err error) {
	defer func() {
		if r := recover(); r != nil { // whatever a broken server sends, the relay goes on
			n.Log.Error("network: reading a server's packs failed", "server", server, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("read packs: %v", r)
		}
	}()
	s := n.server(server)
	if s == nil {
		return false, nil, fmt.Errorf("no server %q", server)
	}
	if s.NoPacks {
		return false, nil, nil // resource-packs = false: nothing of its is served
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id := login.IdentityData{XUID: packFetcherXUID, DisplayName: "beaconpacks", Identity: "6e327061-636b-3300-8000-000000000002"}
	c, conn, err := n.dialServer(ctx, *s, s.probeProtocol(), id, ProbeClientData("beaconpacks"), "", "")
	if err != nil {
		return false, nil, err
	}
	defer conn.Close()
	// Closed, not a read deadline: NetherNet has none.
	defer time.AfterFunc(2*time.Minute, func() { conn.Close() }).Stop()

	// A pack arrives in chunks, each with its place in the file. A server may answer the requests
	// out of order (BDS does for a big pack), so a chunk goes where it says, not after the last.
	type pending struct {
		info   *packet.ResourcePackDataInfo
		data   []byte
		have   map[uint32]bool
		chunks uint32
	}
	downloads := map[string]*pending{}
	asked := map[string]bool{}
	var info *packet.ResourcePacksInfo
	got := 0
	for {
		pks, err := c.ReadPackets()
		if err != nil {
			return changed, list, err
		}
		for _, raw := range pks {
			pid, payload, err := splitPacket(raw)
			if err != nil {
				return changed, list, err
			}
			switch pid {
			case packet.IDDisconnect:
				var pk packet.Disconnect
				_ = decodeInto(&pk, payload)
				return changed, list, fmt.Errorf("disconnected: %s", pk.Message)
			case packet.IDResourcePacksInfo:
				info = &packet.ResourcePacksInfo{}
				if err := decodeInto(info, payload); err != nil {
					return changed, list, err
				}
				list = slices.Clone(payload)
				changed = !n.sameContent(server, pid, payload)
				// Every pack is asked for: the answer's hash tells whether a pack the relay has
				// is still the same; only new or changed ones are then downloaded.
				var ids []string
				for _, t := range info.TexturePacks {
					if t.DownloadURL == "" {
						ids = append(ids, t.UUID.String()+"_"+t.Version)
					}
				}
				if len(ids) == 0 {
					return changed, list, nil
				}
				if err := c.WritePacket(&packet.ResourcePackClientResponse{Response: packet.PackResponseSendPacks, PacksToDownload: ids}); err != nil {
					return changed, list, err
				}
				for _, id := range ids {
					asked[id] = true
				}
				got = len(ids)
			case packet.IDResourcePackStack:
				return changed, list, nil // the server had nothing to send
			case packet.IDResourcePackDataInfo:
				pk := &packet.ResourcePackDataInfo{}
				if err := decodeInto(pk, payload); err != nil {
					return changed, list, err
				}
				key := packKeyOf(pk.UUID, info)
				if !asked[key] || !packKeyRe.MatchString(key) { // the key names the pack's file
					return changed, list, fmt.Errorf("pack %q was not asked for or has no valid id", key)
				}
				if pk.Size > maxPackSize || uint64(pk.ChunkCount) > pk.Size/1024+1 {
					return changed, list, fmt.Errorf("pack %s: %d bytes in %d chunks is not a size a pack can have", key, pk.Size, pk.ChunkCount)
				}
				n.mu.Lock()
				have := n.packs[key]
				n.mu.Unlock()
				// A pack the relay already has is still downloaded (from a server on this machine, so
				// cheap): servers such as Dragonfly send the next pack's info only once the one before
				// has been downloaded, and skipping it left the check waiting for that info until it
				// timed out. It is kept only if its content is new (below).
				_ = have
				downloads[pk.UUID] = &pending{info: pk, data: make([]byte, pk.Size), have: map[uint32]bool{}}
				for i := uint32(0); i < pk.ChunkCount; i++ {
					if err := c.WritePacket(&packet.ResourcePackChunkRequest{UUID: pk.UUID, ChunkIndex: int32(i)}); err != nil {
						return changed, list, err
					}
				}
			case packet.IDResourcePackChunkData:
				var pk packet.ResourcePackChunkData
				if err := decodeInto(&pk, payload); err != nil {
					return changed, list, err
				}
				d := downloads[pk.UUID]
				if d == nil {
					continue
				}
				if d.have[pk.ChunkIndex] {
					continue
				}
				if total := uint64(len(d.data)); pk.DataOffset > total || uint64(len(pk.Data)) > total-pk.DataOffset {
					return changed, list, fmt.Errorf("pack %s: chunk %d (%d bytes at %d) goes past the pack's %d bytes", pk.UUID, pk.ChunkIndex, len(pk.Data), pk.DataOffset, total)
				}
				copy(d.data[pk.DataOffset:], pk.Data)
				d.have[pk.ChunkIndex] = true
				d.chunks++
				if d.chunks < d.info.ChunkCount {
					continue
				}
				sum := sha256.Sum256(d.data)
				if len(d.info.Hash) > 0 && !bytes.Equal(sum[:], d.info.Hash) {
					return changed, list, fmt.Errorf("pack %s: hash mismatch (%d bytes in %d chunks)", pk.UUID, len(d.data), d.chunks)
				}
				key := packKeyOf(pk.UUID, info)
				n.mu.Lock()
				same := n.packs[key] != nil && n.packs[key].srv == sum
				n.mu.Unlock()
				if same {
					got-- // the same pack as the relay's
					if got == 0 {
						return changed, list, nil
					}
					continue
				}
				_ = os.MkdirAll(filepath.Join(n.Dir, "packs"), 0o755)
				if err := atomicfile.WriteFile(filepath.Join(n.Dir, "packs", key+".zip"), d.data, 0o644); err != nil {
					return changed, list, err
				}
				n.mu.Lock()
				replaced := n.packs[key] != nil
				p := n.storePack(key, d.data)
				n.contentGen++
				n.mu.Unlock()
				n.Log.Info("network: downloaded resource pack", "server", server, "pack", key, "bytes", len(d.data))
				if replaced {
					changed = true
					n.packGen.Add(1)
					n.onJoinGenOf(server).Add(1)
					n.Log.Warn("network: a server changed a resource pack but not its version: clients that have the old copy would keep it, so it is served under a version of its own and they download it",
						"server", server, "pack", key, "servedAs", p.servedKey(key))
				}
				got--
				if got == 0 {
					return changed, list, nil
				}
			}
		}
	}
}

// maxPackSize is the largest resource pack taken from a server.
const maxPackSize = 512 << 20

// packKeyRe is a pack key that is safe as a file name: uuid_version.
var packKeyRe = regexp.MustCompile(`^[0-9a-fA-F-]{36}_[0-9A-Za-z]+([.+-][0-9A-Za-z]+)*$`)

// packKeyOf is the uuid_version key of a pack the server names by id ("uuid_version", or the uuid
// alone, then with the version info lists it at).
func packKeyOf(id string, info *packet.ResourcePacksInfo) string {
	if strings.Contains(id, "_") || info == nil {
		return id
	}
	for _, t := range info.TexturePacks {
		if t.UUID.String() == id {
			return id + "_" + t.Version
		}
	}
	return id
}

// packChunkSize is the size of the pack chunks the relay serves.
const packChunkSize = 1024 * 128

// pack is the pack a client asks for by key (uuid_version, as the union lists it).
func (n *Network) pack(key string) *cachedPack {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p := n.served[key]; p != nil {
		return p
	}
	return n.packs[key]
}

// Sessions lists who is on which server.
func (n *Network) Sessions() map[string]string {
	out := map[string]string{}
	n.sessions.Range(func(k, v any) bool {
		out[k.(string)] = v.(*switchSession).serverName()
		return true
	})
	return out
}

// Player is someone connected through the network.
type Player struct {
	XUID, Name, Server, World string
	// Plugin is the plugin that brought the player in (pluginplayers.go), "" for the relay's.
	Plugin string
	// Local: the relay serves them, a plugin brought them in from another game (inprocess.go).
	Local bool
}

// java reports a Java player: only plugins bring those in.
func (p Player) java() bool { return p.Plugin != "" || p.Local }

// Players lists who is connected, by server, then name.
func (n *Network) Players() []Player {
	var out []Player
	n.sessions.Range(func(k, v any) bool {
		s := v.(*switchSession)
		out = append(out, Player{XUID: k.(string), Name: s.id.DisplayName, Server: s.serverName(), World: s.cfg.World, Local: s.java != nil && s.java.Edition != "bedrock"})
		for _, g := range s.ptPlayers() { // split-screen players the server logs in itself
			out = append(out, Player{XUID: g.XUID, Name: g.DisplayName, Server: s.serverName(), World: s.cfg.World})
		}
		return true
	})
	for _, p := range pluginPlayerList() { // a plugin's players (Delta's Java players)
		out = append(out, Player{XUID: p.XUID, Name: p.Name, Server: p.Server, World: pluginPlayerWorld, Plugin: p.Plugin})
	}
	slices.SortFunc(out, func(a, b Player) int {
		if c := strings.Compare(a.Server, b.Server); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

// FindPlayer finds a connected player by gamertag (any case) or XUID.
func (n *Network) FindPlayer(name string) (Player, bool) {
	for _, p := range n.Players() {
		if strings.EqualFold(p.Name, name) || p.XUID == name {
			return p, true
		}
	}
	return Player{}, false
}

// GList describes who is on which server, one line per server, as /glist shows it.
func (n *Network) GList() []string {
	byServer := map[string][]string{}
	players := n.Players()
	for _, p := range players {
		name := p.Name
		byServer[strings.ToLower(p.Server)] = append(byServer[strings.ToLower(p.Server)], name)
	}
	// Java players, as the Java proxy reports them (javaping.go), on the server of the same name.
	java := n.javaPlayersOn()
	order := n.ServerNames()
	for _, j := range java {
		key := strings.ToLower(j.server)
		if !slices.ContainsFunc(order, func(s string) bool { return strings.EqualFold(s, j.server) }) {
			order = append(order, j.server) // a server only the Java proxy has
		}
		byServer[key] = append(byServer[key], j.name)
	}
	total := len(players) + len(java)
	javaN := len(java)
	for _, p := range players {
		if p.java() {
			javaN++
		}
	}
	head := fmt.Sprintf("%d players online.", total)
	if javaN > 0 {
		head = fmt.Sprintf("%d players online (%d Bedrock, %d Java).", total, total-javaN, javaN)
	}
	lines := []string{head}
	for _, name := range order {
		names := byServer[strings.ToLower(name)]
		if len(names) == 0 {
			continue
		}
		slices.SortFunc(names, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
		lines = append(lines, fmt.Sprintf("[%s] (%d): %s", name, len(names), strings.Join(names, ", ")))
	}
	return lines
}

// Send moves players to a server: who is a gamertag, "all", or "current:<server>" for everyone on
// that server. It returns how many were moved.
func (n *Network) Send(who, server string) (int, error) {
	if n.server(server) == nil {
		return 0, fmt.Errorf("no server named %q", server)
	}
	var targets []Player
	switch {
	case strings.EqualFold(who, "all"):
		targets = n.Players()
	case strings.HasPrefix(who, "current:"):
		from := strings.TrimPrefix(who, "current:")
		for _, p := range n.Players() {
			if strings.EqualFold(p.Server, from) {
				targets = append(targets, p)
			}
		}
	default:
		p, ok := n.FindPlayer(who)
		if !ok {
			return 0, fmt.Errorf("%s is not online", who)
		}
		targets = []Player{p}
	}
	to := *n.server(server)
	var moves []func()
	for _, p := range targets {
		if strings.EqualFold(p.Server, server) {
			continue
		}
		if p.Plugin != "" { // the plugin moves its player
			if to.Allows(p.XUID) {
				xuid := p.XUID
				moves = append(moves, func() { _ = n.movePlugin(xuid, to) })
			}
			continue
		}
		v, ok := n.sessions.Load(p.XUID)
		if !ok {
			continue
		}
		s := v.(*switchSession)
		if s.checkSwitch(to, "") == nil {
			moves = append(moves, func() { s.switchTo(to, "") })
		}
	}
	go runBatched(moves, n.sendBatch())
	return len(moves), nil
}

func (n *Network) sendBatch() int {
	if n.SendBatch > 0 {
		return n.SendBatch
	}
	if v, err := strconv.Atoi(env("SEND_BATCH")); err == nil && v > 0 {
		return v
	}
	return 4
}

// runBatched runs the moves, at most batch at a time: moving everyone at once built every
// player's palette and chunks together.
func runBatched(moves []func(), batch int) {
	sem := make(chan struct{}, max(batch, 1))
	var wg sync.WaitGroup
	for _, m := range moves {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			m()
		}()
	}
	wg.Wait()
}

// Switch moves a player (by XUID) to a server.
func (n *Network) Switch(xuid, server string) error {
	s := n.server(server)
	if s == nil {
		return fmt.Errorf("no server named %q", server)
	}
	if _, ok := pluginPlayer(xuid); ok {
		return n.movePlugin(xuid, *s)
	}
	v, ok := n.sessions.Load(xuid)
	if !ok {
		return fmt.Errorf("player %s is not connected through this relay", xuid)
	}
	return v.(*switchSession).requestSwitch(*s, "")
}

// ServerNames lists the servers.
func (n *Network) ServerNames() []string {
	servers := n.conf().servers
	out := make([]string, 0, len(servers))
	for _, s := range servers {
		out = append(out, s.Name)
	}
	return out
}

// serverNamesFor lists the servers the player of xuid may join (allowed), for their /server.
func (n *Network) serverNamesFor(xuid string) []string {
	var out []string
	for _, s := range n.conf().servers {
		if s.Allows(xuid) {
			out = append(out, s.Name)
		}
	}
	return out
}

var _ *ecdsa.PrivateKey

// fingerprint is what the union uses of a cached packet, so a server that encodes the same content
// differently each time (NBT maps have no order) does not count as changed.
func fingerprint(id uint32, payload []byte) string {
	c := &serverContent{}
	c.set(id, payload)
	var b strings.Builder
	switch {
	case c.StartGame != nil:
		g := c.StartGame
		fmt.Fprintf(&b, "%d|%d|%+v|%v|%v|", g.EntityRuntimeID, g.EntityUniqueID, g.PlayerMovementSettings, g.ServerAuthoritativeInventory, g.UseBlockNetworkIDHashes)
		for _, bl := range g.Blocks {
			b.WriteString(bl.Name + ",")
		}
		for _, e := range g.Experiments {
			fmt.Fprintf(&b, "%s=%v,", e.Name, e.Enabled)
		}
	case c.Items != nil:
		// In any order: Dragonfly lists its items in a different order at every join.
		items := make([]string, 0, len(c.Items.Items))
		for _, it := range c.Items.Items {
			items = append(items, fmt.Sprintf("%s=%d", it.Name, it.RuntimeID))
		}
		slices.Sort(items)
		b.WriteString(strings.Join(items, ","))
	case c.Actors != nil:
		var m map[string]any
		_ = nbt.NewDecoderWithEncoding(bytes.NewReader(c.Actors.SerialisedEntityIdentifiers), nbt.NetworkLittleEndian).Decode(&m)
		list, _ := m["idlist"].([]any)
		var ids []string
		for _, e := range list {
			em, _ := e.(map[string]any)
			idv, _ := em["id"].(string)
			ids = append(ids, idv)
		}
		slices.Sort(ids)
		b.WriteString(strings.Join(ids, ","))
	case c.Biomes != nil:
		fmt.Fprintf(&b, "%d", len(c.Biomes.BiomeDefinitions))
	case c.PacksInfo != nil:
		// In any order, as the items: Dragonfly lists its packs in a different order at every start.
		packs := make([]string, 0, len(c.PacksInfo.TexturePacks))
		for _, t := range c.PacksInfo.TexturePacks {
			packs = append(packs, fmt.Sprintf("%s_%s", t.UUID, t.Version))
		}
		slices.Sort(packs)
		b.WriteString(strings.Join(packs, ","))
	case c.PackStack != nil:
		packs := make([]string, 0, len(c.PackStack.TexturePacks))
		for _, t := range c.PackStack.TexturePacks {
			packs = append(packs, fmt.Sprintf("%s_%s", t.UUID, t.Version))
		}
		slices.Sort(packs)
		b.WriteString(strings.Join(packs, ","))
	default:
		return string(payload)
	}
	return b.String()
}

// withoutItemIcon copies item component data without item_properties' minecraft:icon.
func withoutItemIcon(data map[string]any) map[string]any {
	comps, ok := data["components"].(map[string]any)
	if !ok {
		return data
	}
	props, ok := comps["item_properties"].(map[string]any)
	if !ok {
		return data
	}
	np := make(map[string]any, len(props))
	for k, v := range props {
		if k != "minecraft:icon" {
			np[k] = v
		}
	}
	nc := make(map[string]any, len(comps))
	for k, v := range comps {
		nc[k] = v
	}
	nc["item_properties"] = np
	out := make(map[string]any, len(data))
	for k, v := range data {
		out[k] = v
	}
	out["components"] = nc
	return out
}

// rejoinTarget is where a player sent to join again for new packs was going, until when.
type rejoinTarget struct {
	server string
	until  time.Time
}

// rejoinWindow is how long the server a player was moving to is kept for their join again.
const rejoinWindow = 2 * time.Minute

// rememberRejoin keeps server as where xuid lands on joining again within rejoinWindow.
func (n *Network) rememberRejoin(xuid, server string) {
	if xuid != "" && server != "" {
		n.rejoinTo.Store(xuid, rejoinTarget{server: server, until: time.Now().Add(rejoinWindow)})
	}
}

// pruneRejoins drops the rejoin targets past their window.
func (n *Network) pruneRejoins(now time.Time) {
	n.rejoinTo.Range(func(k, v any) bool {
		if now.After(v.(rejoinTarget).until) {
			n.rejoinTo.CompareAndDelete(k, v)
		}
		return true
	})
}

// takeRejoin returns, once, the server xuid was moving to when sent to join again, if still fresh.
func (n *Network) takeRejoin(xuid string) string {
	v, ok := n.rejoinTo.LoadAndDelete(xuid)
	if !ok {
		return ""
	}
	t := v.(rejoinTarget)
	if time.Now().After(t.until) {
		return ""
	}
	return t.server
}
