package plugins

import (
	"encoding/json"
	"errors"
	"strings"
)

// Plugin API 2: players a plugin brings onto the network (Delta's Java players), Beacon's
// commands and chat rules for them, and Beacon's actions on them. See docs/plugins.md.

// Refusal is an error a Host returns when Beacon refuses a player (banned, closed network, not on
// a server's allowed list): Message is what the player reads. login.sign and players.join answer
// it with error code -32005.
type Refusal struct{ Message string }

func (r *Refusal) Error() string { return r.Message }

// JavaPlayer is a player a plugin reports (players.join).
type JavaPlayer struct {
	XUID string `json:"xuid"`
	Name string `json:"name"`
	// UUID is the player's own account UUID (a Java profile's), for the log.
	UUID string `json:"uuid,omitempty"`
	// Server is the backend they are on (a name from backends.list).
	Server string `json:"server"`
	// Address is where they connected from (ip or ip:port).
	Address string `json:"address,omitempty"`
	// Proxied: the player came through a Java proxy (Velocity) that checks bans itself.
	Proxied bool `json:"proxied,omitempty"`
}

// Command is one of Beacon's commands, as commands.list gives it.
type Command struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Usage       string `json:"usage,omitempty"`
	// Check marks a command Beacon only checks (msg, tell...: refused while muted) and otherwise
	// leaves to the server: commands.run answers handled = false unless it refused it. Offer no
	// completion of your own for these.
	Check bool `json:"check,omitempty"`
}

// CommandResult is commands.run's result.
type CommandResult struct {
	// Handled is false for a command Beacon does not answer: send it on to the server as typed.
	Handled bool     `json:"handled"`
	Lines   []string `json:"lines,omitempty"`
}

// ChatResult is chat.check's result.
type ChatResult struct {
	// Allow is false when the line must not reach the server (Lines say why).
	Allow bool     `json:"allow"`
	Lines []string `json:"lines,omitempty"`
}

// PlayerHost is what Beacon gives plugins with the players and commands permissions (API 2). A
// Host without it answers those methods with "unsupported".
type PlayerHost interface {
	PlayerJoin(plugin string, p JavaPlayer) error
	PlayerLeave(plugin, xuid string)
	PlayerSwitch(plugin, xuid, server string) error
	ChatCheck(plugin, xuid, message string) (ChatResult, error)
	// Commands are Beacon's commands the player of xuid may use; "" for those everyone may.
	Commands(xuid string) []Command
	RunCommand(plugin, xuid, line string) (CommandResult, error)
	Complete(xuid, line string) []string
}

func (p *plugin) playerHost() (PlayerHost, error) {
	if ph, ok := p.m.Host.(PlayerHost); ok {
		return ph, nil
	}
	return nil, &rpcError{Code: codeUnsupported, Message: ErrUnsupported.Error()}
}

func badParams(err error) error { return &rpcError{Code: codeInvalidParams, Message: err.Error()} }

func asRPC(err error) error {
	var r *Refusal
	if errors.As(err, &r) {
		return &rpcError{Code: codeRefused, Message: r.Message}
	}
	return err
}

// owns reports whether this plugin reported the player of xuid.
func (p *plugin) owns(xuid string) bool {
	p.m.ownersMu.Lock()
	defer p.m.ownersMu.Unlock()
	return p.m.owners[xuid] == p.name
}

func (p *plugin) handlePlayers(method string, params json.RawMessage) (any, error) {
	h, err := p.playerHost()
	if err != nil {
		return nil, err
	}
	var a struct {
		JavaPlayer
		Message string `json:"message"`
	}
	if err := json.Unmarshal(params, &a); err != nil {
		return nil, badParams(err)
	}
	if a.XUID == "" {
		return nil, badParams(errors.New("xuid is missing"))
	}
	switch method {
	case "players.join":
		if a.Name == "" || a.Server == "" {
			return nil, badParams(errors.New("players.join needs xuid, name and server"))
		}
		p.m.ownersMu.Lock()
		if o, ok := p.m.owners[a.XUID]; ok && o != p.name {
			p.m.ownersMu.Unlock()
			return nil, &rpcError{Code: codeFailed, Message: "that player is another plugin's"}
		}
		p.m.ownersMu.Unlock()
		if err := h.PlayerJoin(p.name, a.JavaPlayer); err != nil {
			return nil, asRPC(err)
		}
		p.m.ownersMu.Lock()
		if p.m.owners == nil {
			p.m.owners = map[string]string{}
		}
		p.m.owners[a.XUID] = p.name
		p.m.ownersMu.Unlock()
		return nil, nil
	}
	if !p.owns(a.XUID) {
		return nil, &rpcError{Code: codeFailed, Message: "no player " + a.XUID + " joined through this plugin"}
	}
	switch method {
	case "players.leave":
		p.m.ownersMu.Lock()
		delete(p.m.owners, a.XUID)
		p.m.ownersMu.Unlock()
		h.PlayerLeave(p.name, a.XUID)
		return nil, nil
	case "players.switch":
		if a.Server == "" {
			return nil, badParams(errors.New("players.switch needs server"))
		}
		return nil, asRPC(h.PlayerSwitch(p.name, a.XUID, a.Server))
	default: // chat.check
		return h.ChatCheck(p.name, a.XUID, a.Message)
	}
}

func (p *plugin) handleCommands(method string, params json.RawMessage) (any, error) {
	h, err := p.playerHost()
	if err != nil {
		return nil, err
	}
	var a struct {
		XUID string `json:"xuid"`
		Line string `json:"line"`
	}
	if err := json.Unmarshal(params, &a); err != nil {
		return nil, badParams(err)
	}
	if a.XUID != "" && !p.owns(a.XUID) {
		return nil, &rpcError{Code: codeFailed, Message: "no player " + a.XUID + " joined through this plugin"}
	}
	switch method {
	case "commands.list":
		return map[string]any{"commands": h.Commands(a.XUID)}, nil
	}
	if a.XUID == "" {
		return nil, badParams(errors.New("xuid is missing"))
	}
	line := strings.TrimPrefix(strings.TrimLeft(a.Line, " "), "/") // a trailing space asks for the next argument
	if method == "commands.complete" {
		return map[string]any{"suggestions": h.Complete(a.XUID, line)}, nil
	}
	if line == "" {
		return CommandResult{}, nil
	}
	return h.RunCommand(p.name, a.XUID, line)
}

// helloCommands are the commands everyone may use, for hello's result (nil without commands).
func (p *plugin) helloCommands() []Command {
	if !p.has(PermCommands) {
		return nil
	}
	if h, ok := p.m.Host.(PlayerHost); ok {
		return h.Commands("")
	}
	return nil
}

// dropPlayers forgets the players of a plugin whose connection ended.
func (m *Manager) dropPlayers(plugin string) {
	var gone []string
	m.ownersMu.Lock()
	for x, o := range m.owners {
		if o == plugin {
			gone = append(gone, x)
			delete(m.owners, x)
		}
	}
	m.ownersMu.Unlock()
	if h, ok := m.Host.(PlayerHost); ok {
		for _, x := range gone {
			h.PlayerLeave(plugin, x)
		}
	}
}

// owner is the running plugin that reported the player of xuid.
func (m *Manager) owner(xuid string) *plugin {
	if m == nil {
		return nil
	}
	m.ownersMu.Lock()
	name, ok := m.owners[xuid]
	m.ownersMu.Unlock()
	if !ok {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.plugins[name]
	if p == nil || !p.has(PermPlayers) {
		return nil
	}
	return p
}

// ErrNotPluginPlayer is returned for a player no plugin reported.
var ErrNotPluginPlayer = errors.New("not a plugin's player")

func (m *Manager) tell(xuid, method string, params map[string]any) error {
	p := m.owner(xuid)
	if p == nil {
		return ErrNotPluginPlayer
	}
	params["xuid"] = xuid
	p.mu.Lock()
	c := p.conn
	p.mu.Unlock()
	if c == nil {
		return errors.New("the plugin is not connected")
	}
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(message{Method: method, Params: b})
}

// Kick asks the player's plugin to disconnect them with reason (player.kick).
func (m *Manager) Kick(xuid, reason string) error {
	return m.tell(xuid, "player.kick", map[string]any{"reason": reason})
}

// Message asks the player's plugin to show them lines (player.message), in Bedrock formatting
// (§ codes).
func (m *Manager) Message(xuid string, lines ...string) error {
	return m.tell(xuid, "player.message", map[string]any{"lines": lines})
}

// Move asks the player's plugin to move them to server (player.move); the plugin reports
// players.switch once they are there.
func (m *Manager) Move(xuid, server string) error {
	return m.tell(xuid, "player.move", map[string]any{"server": server})
}
