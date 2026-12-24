package plugin

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Role is who may use a command.
type Role string

const (
	Everyone  Role = ""
	Moderator Role = "moderator" // and admins
	Admin     Role = "admin"
)

// Param is an argument of a command, which the game suggests while the player types.
type Param struct {
	Name string `json:"name"`
	// Type is "string", "text" (the rest of the line), "int", "float", "bool", "player", "server" or
	// "enum" with Options.
	Type     string   `json:"type"`
	Options  []string `json:"options,omitempty"`
	Optional bool     `json:"optional,omitempty"`
}

// Command is a command players can use on every server.
type Command struct {
	Name        string
	Description string
	Aliases     []string
	Role        Role
	// Permission is a permission node players need, such as "queue.skip" (Player.HasPermission).
	Permission string
	// Params are its arguments. For a command with more than one form, use Forms.
	Params []Param
	Forms  [][]Param
	Run    func(c *Call)
}

// Call is a command being run.
type Call struct {
	Player *Player
	// Label is the name or alias that was typed.
	Label string
	// Args are the arguments, "quoted ones" as one; Raw is what was typed after the command.
	Args []string
	Raw  string

	mu    sync.Mutex
	lines []string
}

// Arg is the i-th argument, or "" when there are fewer.
func (c *Call) Arg(i int) string {
	if i < 0 || i >= len(c.Args) {
		return ""
	}
	return c.Args[i]
}

// Reply sends the player a line when Run returns. In a Run that takes long, use c.Player.Message.
func (c *Call) Reply(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

// Replyf is Reply with fmt.Sprintf.
func (c *Call) Replyf(format string, a ...any) { c.Reply(fmt.Sprintf(format, a...)) }

func commandName(s string) string { return strings.ToLower(strings.TrimPrefix(s, "/")) }

// Command adds a command. It takes the place of Beacon's or a server's command with that name until
// it is removed or the plugin stops. It can't be another plugin's.
func (b *Beacon) Command(c Command) error {
	name := commandName(c.Name)
	forms := c.Forms
	if len(c.Params) > 0 {
		forms = append([][]Param{c.Params}, forms...)
	}
	b.mu.Lock()
	old, had := b.commands[name]
	b.commands[name] = c.Run
	b.mu.Unlock()
	err := b.do("proxy.register_command", args{"name": name, "description": c.Description, "aliases": c.Aliases,
		"role": c.Role, "permission": c.Permission, "overloads": forms}, nil)
	if err != nil {
		b.mu.Lock()
		delete(b.commands, name)
		if had {
			b.commands[name] = old
		}
		b.mu.Unlock()
		return fmt.Errorf("command /%s: %w", name, err)
	}
	return nil
}

// RemoveCommand takes a command away.
func (b *Beacon) RemoveCommand(name string) error {
	name = commandName(name)
	b.mu.Lock()
	delete(b.commands, name)
	b.mu.Unlock()
	return b.do("proxy.unregister_command", args{"name": name}, nil)
}

func (b *Beacon) runCommand(params json.RawMessage) any {
	var a struct {
		Player  *Player  `json:"player"`
		Command string   `json:"command"`
		Label   string   `json:"label"`
		Args    []string `json:"args"`
		Raw     string   `json:"raw"`
	}
	if json.Unmarshal(params, &a) != nil || a.Player == nil {
		return none{}
	}
	a.Player.b = b
	b.mu.Lock()
	run := b.commands[a.Command]
	b.mu.Unlock()
	if run == nil {
		return none{}
	}
	c := &Call{Player: a.Player, Label: a.Label, Args: a.Args, Raw: a.Raw}
	run(c)
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{"lines": c.lines}
}
