package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

// Plugin API 3, events: a plugin subscribes with events.subscribe, and Beacon tells it (a
// notification) or asks it (a request, whose answer decides) event.<name>. The Manager is the
// relay's bridge.Hooks. See docs/plugins.md.

// questions are the events Beacon asks about, and how long it waits for an answer; a plugin that is
// late is passed over, as if it had nothing to say.
var questions = map[string]time.Duration{
	"login_check":   5 * time.Second,
	"login":         10 * time.Second,
	"choose_server": 10 * time.Second,
	"before_switch": 5 * time.Second,
	"kicked":        5 * time.Second,
	"chat":          3 * time.Second,
	"command":       3 * time.Second,
	"packet":        500 * time.Millisecond,
	"server_list":   time.Second,
}

// told are the events Beacon only tells about.
var told = []string{"join", "leave", "switch", "config", "login_refused", "reload", "message"}

// commandTimeout is how long a plugin's command may take to answer.
const commandTimeout = time.Minute

// packetPause is how long a plugin is not asked about packets after it was late with one.
const packetPause = 5 * time.Second

type subscription struct {
	p        *plugin
	c        *rpcConn
	priority int
	observe  bool // told, never waited for
}

// subTable is who gets what; replaced whole at every change.
type subTable struct {
	events  map[string][]subscription
	packets [2]map[uint32][]subscription // to the server, to the client
}

type eventWant struct {
	Event    string `json:"event"`
	Priority int    `json:"priority"`
	Observe  bool   `json:"observe"`
	// Packets and From are for the packet event: the ids wanted, and whose packets ("client",
	// "server", or "" for both).
	Packets []uint32 `json:"packets"`
	From    string   `json:"from"`
}

// connSubs are one connection's subscriptions.
type connSubs struct {
	c     *rpcConn
	p     *plugin
	wants []eventWant
}

func (p *plugin) subscribe(c *rpcConn, params json.RawMessage) error {
	var a struct {
		Events []eventWant `json:"events"`
	}
	if err := json.Unmarshal(params, &a); err != nil {
		return badParams(err)
	}
	for _, w := range a.Events {
		_, ask := questions[w.Event]
		if !ask && !slices.Contains(told, w.Event) {
			return badParams(fmt.Errorf("no event %q", w.Event))
		}
		if w.Event == "login_check" && !p.has(PermInspect) {
			return &rpcError{Code: codeDenied, Message: "this plugin does not have the permission " + PermInspect}
		}
		if w.Event == "packet" && len(w.Packets) == 0 {
			return badParams(errors.New("the packet event needs packets: the ids you want"))
		}
		if w.From != "" && w.From != "client" && w.From != "server" {
			return badParams(fmt.Errorf(`from %q: use "client" or "server"`, w.From))
		}
	}
	p.m.changeSubs(func(all []connSubs) []connSubs {
		for i := range all {
			if all[i].c == c {
				all[i].wants = append(slices.Clone(all[i].wants), a.Events...)
				return all
			}
		}
		return append(all, connSubs{c, p, a.Events})
	})
	return nil
}

// dropConn forgets the subscriptions and commands of a connection that ended.
func (m *Manager) dropConn(c *rpcConn) {
	m.changeSubs(func(all []connSubs) []connSubs {
		return slices.DeleteFunc(all, func(s connSubs) bool { return s.c == c })
	})
	m.forgetPluginOf(c)
	m.cmdMu.Lock()
	n := len(m.commands)
	m.commands = slices.DeleteFunc(m.commands, func(r registered) bool { return r.c == c })
	changed := n != len(m.commands)
	m.dropRoutes(c)
	m.cmdMu.Unlock()
	if changed {
		m.commandsChanged()
	}
}

func (m *Manager) changeSubs(change func([]connSubs) []connSubs) {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	m.subs = change(slices.Clone(m.subs))
	t := &subTable{events: map[string][]subscription{}}
	t.packets[0], t.packets[1] = map[uint32][]subscription{}, map[uint32][]subscription{}
	for _, cs := range m.subs {
		for _, w := range cs.wants {
			s := subscription{cs.p, cs.c, w.Priority, w.Observe}
			if w.Event != "packet" {
				t.events[w.Event] = append(t.events[w.Event], s)
				continue
			}
			for _, id := range w.Packets {
				if w.From != "server" {
					t.packets[0][id] = append(t.packets[0][id], s)
				}
				if w.From != "client" {
					t.packets[1][id] = append(t.packets[1][id], s)
				}
			}
		}
	}
	order := func(list []subscription) {
		slices.SortStableFunc(list, func(a, b subscription) int { // higher first, then by name
			if a.priority != b.priority {
				return b.priority - a.priority
			}
			return strings.Compare(a.p.name, b.p.name)
		})
	}
	for _, l := range t.events {
		order(l)
	}
	for i := range t.packets {
		for _, l := range t.packets[i] {
			order(l)
		}
	}
	m.table.Store(t)
}

func (m *Manager) subscribers(event string) []subscription {
	if t := m.table.Load(); t != nil {
		return t.events[event]
	}
	return nil
}

func (m *Manager) tellAll(event string, params any) {
	for _, s := range m.subscribers(event) {
		s.c.notify("event."+event, params)
	}
}

// askAll asks each subscriber in turn. params is made anew for each, so that one sees what those
// before it changed; use takes an answer and reports whether to go on to the next.
func (m *Manager) askAll(event string, params func() any, use func(json.RawMessage) bool) {
	for _, s := range m.subscribers(event) {
		if s.observe {
			s.c.notify("event."+event, params())
			continue
		}
		b, err := s.c.ask("event."+event, params(), questions[event])
		if err != nil {
			s.p.log().Warn("plugins: no answer to an event, going on without the plugin", "event", event, "err", err)
			continue
		}
		if !use(b) {
			return
		}
	}
}

// verdict is an answer to a question; every field is optional.
type verdict struct {
	Allow      *bool   `json:"allow"`
	Message    *string `json:"message"`
	Server     string  `json:"server"`
	Disconnect string  `json:"disconnect"`
	Line       *string `json:"line"`
}

func (v verdict) no() bool { return v.Allow != nil && !*v.Allow }

func (v verdict) text(otherwise string) string {
	if v.Message != nil {
		return *v.Message
	}
	return otherwise
}

func (m *Manager) askVerdict(event string, params func() any, use func(verdict) bool) {
	m.askAll(event, params, func(b json.RawMessage) bool {
		var v verdict
		_ = json.Unmarshal(b, &v)
		return use(v)
	})
}

type fields = map[string]any

// CheckLogin is bridge.Hooks.
func (m *Manager) CheckLogin(d bridge.LoginDetails) (message string, refused bool) {
	m.askVerdict("login_check", func() any { return d }, func(v verdict) bool {
		if v.no() {
			message, refused = v.text("You can't join right now."), true
		}
		return !refused
	})
	return message, refused
}

// LoginRefused is bridge.Hooks.
func (m *Manager) LoginRefused(p bridge.PlayerInfo, why string) {
	m.tellAll("login_refused", fields{"player": p, "reason": why})
}

// Reloading tells the plugins that the owner reloads Beacon: they read their own files again.
func (m *Manager) Reloading() { m.tellAll("reload", fields{}) }

// Login is bridge.Hooks.
func (m *Manager) Login(p bridge.PlayerInfo) (message string, refused bool) {
	defer func() {
		if refused {
			m.forgetPlayer(p.XUID)
		}
	}()
	m.askVerdict("login", func() any { return fields{"player": p} }, func(v verdict) bool {
		if v.no() {
			message, refused = v.text("You can't join right now."), true
		}
		return !refused
	})
	return message, refused
}

// ChooseServer is bridge.Hooks.
func (m *Manager) ChooseServer(p bridge.PlayerInfo, order []string) (server string) {
	m.askVerdict("choose_server", func() any { return fields{"player": p, "servers": order, "server": server} }, func(v verdict) bool {
		if v.Server != "" {
			server = v.Server
		}
		return true
	})
	return server
}

// BeforeSwitch is bridge.Hooks.
func (m *Manager) BeforeSwitch(p bridge.PlayerInfo, server, reason string) (to, message string, refused bool) {
	to = server
	m.askVerdict("before_switch", func() any { return fields{"player": p, "server": to, "reason": reason} }, func(v verdict) bool {
		if v.no() {
			message, refused = v.text(""), true
			return false
		}
		if v.Server != "" {
			to = v.Server
		}
		return true
	})
	return to, message, refused
}

// Kicked is bridge.Hooks.
func (m *Manager) Kicked(p bridge.PlayerInfo, server, reason string, next []string) (to, disconnect string) {
	m.askVerdict("kicked", func() any { return fields{"player": p, "server": server, "reason": reason, "next": next} }, func(v verdict) bool {
		to, disconnect = v.Server, v.Disconnect
		return to == "" && disconnect == ""
	})
	return to, disconnect
}

// Chat is bridge.Hooks.
func (m *Manager) Chat(p bridge.PlayerInfo, message string) (string, bool) {
	ok := true
	m.askVerdict("chat", func() any { return fields{"player": p, "message": message} }, func(v verdict) bool {
		ok = !v.no()
		message = v.text(message)
		return ok
	})
	return message, ok
}

// Command is bridge.Hooks.
func (m *Manager) Command(p bridge.PlayerInfo, line string) (string, bool) {
	ok := true
	m.askVerdict("command", func() any { return fields{"player": p, "line": line} }, func(v verdict) bool {
		ok = !v.no()
		if v.Line != nil {
			line = *v.Line
		}
		return ok
	})
	return line, ok
}

// ServerList is bridge.Hooks.
func (m *Manager) ServerList(e bridge.ListEntry) bridge.ListEntry {
	m.askAll("server_list", func() any { return e }, func(b json.RawMessage) bool {
		next := e
		if json.Unmarshal(b, &next) == nil {
			e = next
		}
		return true
	})
	return e
}

// WantsPacket is bridge.Hooks.
func (m *Manager) WantsPacket(toClient bool, id uint32) bool {
	t := m.table.Load()
	return t != nil && len(t.packets[dir(toClient)][id]) > 0
}

func dir(toClient bool) int {
	if toClient {
		return 1
	}
	return 0
}

// Packet is bridge.Hooks: the payload to go on with, nil for the one given.
func (m *Manager) Packet(xuid string, toClient bool, id uint32, payload []byte) (out []byte, ok bool) {
	t := m.table.Load()
	if t == nil {
		return nil, true
	}
	from := "client"
	if toClient {
		from = "server"
	}
	for _, s := range t.packets[dir(toClient)][id] {
		now := payload
		if out != nil {
			now = out
		}
		params := fields{"xuid": xuid, "from": from, "id": id, "payload": now} // []byte is base64 in JSON
		if s.observe {
			s.c.notify("event.packet", params)
			continue
		}
		if time.Now().UnixNano() < s.p.packetsOff.Load() {
			continue
		}
		b, err := s.c.ask("event.packet", params, questions["packet"])
		if err != nil {
			s.p.packetsOff.Store(time.Now().Add(packetPause).UnixNano())
			s.p.log().Warn("plugins: no answer about a packet, not asking the plugin about packets for a while", "id", id, "for", packetPause, "err", err)
			continue
		}
		var a struct {
			Drop    bool    `json:"drop"`
			Payload *[]byte `json:"payload"`
		}
		if json.Unmarshal(b, &a) != nil {
			continue
		}
		if a.Drop {
			return nil, false
		}
		if a.Payload != nil {
			out = *a.Payload
			if out == nil {
				out = []byte{}
			}
		}
	}
	return out, true
}

// Joined, Left and Switched are bridge.Hooks.
func (m *Manager) Joined(p bridge.PlayerInfo) { m.tellAll("join", fields{"player": p}) }
func (m *Manager) Left(p bridge.PlayerInfo) {
	m.tellAll("leave", fields{"player": p})
	if n := m.network(); n != nil {
		for _, q := range n.PlayerInfos() {
			if q.XUID == p.XUID {
				return // they joined again before their old connection ended
			}
		}
	}
	m.forgetPlayer(p.XUID)
}

// ServerMessage is bridge.Hooks.
func (m *Manager) ServerMessage(p bridge.PlayerInfo, channel string, data []byte) {
	m.tellAll("message", fields{"player": p, "channel": channel, "data": data})
}

func (m *Manager) Switched(p bridge.PlayerInfo, from string) {
	m.tellAll("switch", fields{"player": p, "from": from})
}

// registered is a plugin's command.
type registered struct {
	p    *plugin
	c    *rpcConn
	spec bridge.CommandSpec
}

func (r registered) names() []string { return append([]string{r.spec.Name}, r.spec.Aliases...) }

func (r registered) allows(q bridge.PlayerInfo) bool {
	role := q.Role
	if !r.p.m.Allowed(q.XUID, role, r.spec.Permission) {
		return false
	}
	switch r.spec.Role {
	case "admin":
		return role == "admin"
	case "moderator":
		return role != ""
	}
	return true
}

func (p *plugin) registerCommand(c *rpcConn, params json.RawMessage) error {
	r := registered{p: p, c: c}
	if err := json.Unmarshal(params, &r.spec); err != nil {
		return badParams(err)
	}
	s := &r.spec
	s.Name = strings.ToLower(strings.TrimPrefix(s.Name, "/"))
	for i, a := range s.Aliases {
		s.Aliases[i] = strings.ToLower(strings.TrimPrefix(a, "/"))
	}
	if s.Role != "" && s.Role != "admin" && s.Role != "moderator" {
		return badParams(fmt.Errorf(`role %q: use "admin", "moderator" or ""`, s.Role))
	}
	for _, o := range s.Overloads {
		for _, a := range o {
			switch a.Type {
			case "string", "text", "int", "float", "bool", "player", "server", "enum":
			default:
				return badParams(fmt.Errorf("parameter %s has no type %q", a.Name, a.Type))
			}
		}
	}
	m := p.m
	m.cmdMu.Lock()
	defer m.cmdMu.Unlock()
	for _, n := range r.names() {
		if n == "" || strings.ContainsAny(n, " \t\"") {
			return badParams(fmt.Errorf("command name %q", n))
		}
		for _, o := range m.commands {
			if o.c != c && slices.Contains(o.names(), n) && o.p != p {
				return &rpcError{Code: codeFailed, Message: "/" + n + " is already plugin " + o.p.name + "'s command"}
			}
		}
	}
	m.commands = slices.DeleteFunc(m.commands, func(o registered) bool { return o.p == p && o.spec.Name == s.Name })
	m.commands = append(m.commands, r)
	m.commandsChanged()
	return nil
}

func (p *plugin) unregisterCommand(name string) error {
	name = strings.ToLower(strings.TrimPrefix(name, "/"))
	m := p.m
	m.cmdMu.Lock()
	defer m.cmdMu.Unlock()
	n := len(m.commands)
	m.commands = slices.DeleteFunc(m.commands, func(o registered) bool { return o.p == p && o.spec.Name == name })
	if n == len(m.commands) {
		return &rpcError{Code: codeFailed, Message: "this plugin has no command /" + name}
	}
	m.commandsChanged()
	return nil
}

// commandsChanged has the players' command lists sent again, once for a run of changes.
func (m *Manager) commandsChanged() {
	if m.refreshing.Swap(true) {
		return
	}
	time.AfterFunc(300*time.Millisecond, func() {
		m.refreshing.Store(false)
		if n := m.network(); n != nil {
			n.RefreshCommands()
		}
	})
}

// OwnsCommand is bridge.Hooks.
func (m *Manager) OwnsCommand(name string) bool {
	name = strings.ToLower(name)
	m.cmdMu.Lock()
	defer m.cmdMu.Unlock()
	return slices.ContainsFunc(m.commands, func(r registered) bool { return slices.Contains(r.names(), name) })
}

// Commands is bridge.Hooks.
func (m *Manager) Commands(p bridge.PlayerInfo) []bridge.CommandSpec {
	m.cmdMu.Lock()
	defer m.cmdMu.Unlock()
	var out []bridge.CommandSpec
	for _, r := range m.commands {
		if r.allows(p) {
			out = append(out, r.spec)
		}
	}
	return out
}

// RunCommand is bridge.Hooks.
func (m *Manager) RunCommand(p bridge.PlayerInfo, line string, say func(string)) bool {
	line = strings.TrimPrefix(strings.TrimSpace(line), "/")
	label, raw, _ := strings.Cut(line, " ")
	label = strings.ToLower(label)
	m.cmdMu.Lock()
	i := slices.IndexFunc(m.commands, func(r registered) bool { return slices.Contains(r.names(), label) })
	if i < 0 || !m.commands[i].allows(p) {
		m.cmdMu.Unlock()
		return false
	}
	r := m.commands[i]
	m.cmdMu.Unlock()
	raw = strings.TrimSpace(raw)
	args := bridge.SplitArguments(raw)
	if args == nil {
		args = []string{}
	}
	go func() {
		b, err := r.c.ask("event.command_run", fields{"player": p, "command": r.spec.Name, "label": label, "args": args, "raw": raw}, commandTimeout)
		if err != nil {
			r.p.log().Warn("plugins: a command failed", "command", r.spec.Name, "player", p.Name, "err", err)
			say("§cThat command didn't work. Try again in a moment.")
			return
		}
		var a struct {
			Lines []string `json:"lines"`
		}
		_ = json.Unmarshal(b, &a)
		for _, l := range a.Lines {
			say(l)
		}
	}()
	return true
}

var errClosed = errors.New("the plugin's connection closed")

// ask sends the plugin a request and waits for its answer.
func (r *rpcConn) ask(method string, params any, wait time.Duration) (json.RawMessage, error) {
	b, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := "b" + strconv.FormatUint(r.seq.Add(1), 10)
	ch := make(chan message, 1)
	r.waiting.Store(id, ch)
	defer r.waiting.Delete(id)
	qid, _ := json.Marshal(id)
	if err := r.send(message{ID: qid, Method: method, Params: b}); err != nil {
		return nil, err
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	case <-r.gone:
		return nil, errClosed
	case <-t.C:
		return nil, fmt.Errorf("no answer within %s", wait)
	}
}

// answered hands an answer to the ask that waits for it.
func (r *rpcConn) answered(m message) {
	var id string
	if json.Unmarshal(m.ID, &id) != nil {
		return
	}
	if ch, ok := r.waiting.LoadAndDelete(id); ok {
		ch.(chan message) <- m
	}
}
