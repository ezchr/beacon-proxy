package plugin

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Player is a player on the network, Bedrock or Java, as they were when Beacon gave them.
type Player struct {
	XUID string `json:"xuid"`
	Name string `json:"name"`
	UUID string `json:"uuid"`
	// Server is the server they are on, empty until they are on one.
	Server string `json:"server"`
	// Address is where they connected from: ip or ip:port.
	Address string `json:"address"`
	// Edition is "bedrock" or "java".
	Edition string `json:"edition"`
	// Role is "admin", "moderator" or "" (beacon.toml).
	Role string `json:"role"`
	// World is the Friends-tab world or address door they came in by.
	World string `json:"world"`
	// JoinAddress is the address they typed.
	JoinAddress string `json:"join_address"`
	// Protocol and Version are the game's, e.g. "1.26.70".
	Protocol int32  `json:"protocol"`
	Version  string `json:"version"`
	Language string `json:"language"` // en_US
	// DeviceOS is the login's number for the device (1 Android, 2 iOS, 7 Windows...).
	DeviceOS    int    `json:"device_os"`
	DeviceModel string `json:"device_model"`
	// Ping is in milliseconds, -1 when it is not known.
	Ping int `json:"ping"`
	// Plugin is the plugin that brought them in, if one did.
	Plugin string `json:"plugin"`
	// SplitScreen marks a split-screen player on another player's console.
	SplitScreen bool      `json:"split_screen"`
	Since       time.Time `json:"since"`

	b *Beacon
}

// IsAdmin reports whether they are one of beacon.toml's admins.
func (p *Player) IsAdmin() bool { return p.Role == "admin" }

// IsStaff reports whether they are an admin or a moderator.
func (p *Player) IsStaff() bool { return p.Role != "" }

// Refresh asks Beacon for the player again, to see their server and ping now.
func (p *Player) Refresh() error {
	n, err := p.b.PlayerByXUID(p.XUID)
	if err == nil {
		*p = *n
	}
	return err
}

type args = map[string]any

// Message sends lines of chat (§ codes for colours).
func (p *Player) Message(lines ...string) error {
	return p.b.do("proxy.message", args{"xuid": p.XUID, "lines": lines}, nil)
}

// Title is a title on the screen. The times are in ticks, 20 a second; all 0 for the usual ones.
type Title struct {
	Title     string `json:"title,omitempty"`
	Subtitle  string `json:"subtitle,omitempty"`
	ActionBar string `json:"action_bar,omitempty"`
	FadeIn    int    `json:"fade_in,omitempty"`
	Stay      int    `json:"stay,omitempty"`
	FadeOut   int    `json:"fade_out,omitempty"`
}

// ShowTitle shows a title.
func (p *Player) ShowTitle(t Title) error {
	return p.b.do("proxy.title", struct {
		XUID string `json:"xuid"`
		Title
	}{p.XUID, t}, nil)
}

// ActionBar shows a line above the hotbar.
func (p *Player) ActionBar(text string) error { return p.ShowTitle(Title{ActionBar: text}) }

// Toast shows a small box at the top of the screen.
func (p *Player) Toast(title, message string) error {
	return p.b.do("proxy.toast", args{"xuid": p.XUID, "title": title, "message": message}, nil)
}

// Kick disconnects them.
func (p *Player) Kick(reason string) error {
	return p.b.do("proxy.kick", args{"xuid": p.XUID, "reason": reason}, nil)
}

// Ban puts them in Beacon's ban list (/banlist, /unban) for d, 0 for good. It does not kick them.
func (p *Player) Ban(reason string, d time.Duration) error { return p.b.Ban(p.XUID, p.Name, reason, d) }

// Connect moves them to another server, and returns once they are there or can't go: the error says
// why, in words for them.
func (p *Player) Connect(server string) error {
	return p.b.do("proxy.connect", args{"xuid": p.XUID, "server": server}, nil)
}

// Transfer sends them to another address (host:port), off this network. It must be a server for their
// Edition: a Java player needs a Java server's address.
func (p *Player) Transfer(address string) error {
	return p.b.do("proxy.transfer", args{"xuid": p.XUID, "address": address}, nil)
}

// SendPacket sends their game a packet: its id and what comes after the header.
func (p *Player) SendPacket(id uint32, payload []byte) error {
	return p.b.do("proxy.packet", args{"xuid": p.XUID, "to": "client", "id": id, "payload": payload}, nil)
}

// SendPacketToServer sends their server a packet, as if their game had.
func (p *Player) SendPacketToServer(id uint32, payload []byte) error {
	return p.b.do("proxy.packet", args{"xuid": p.XUID, "to": "server", "id": id, "payload": payload}, nil)
}

// Button is a button of a Menu, with an optional picture: a web address, or a path in the game's
// textures (textures/items/diamond).
type Button struct {
	Text, Image string
}

// Menu is a list of buttons.
type Menu struct {
	Title, Text string
	Buttons     []Button
}

// ShowMenu shows a menu and waits for the answer: the button's place in the list, -1 when they
// closed it.
func (p *Player) ShowMenu(m Menu) (int, error) {
	buttons := []args{}
	for _, b := range m.Buttons {
		x := args{"text": b.Text}
		if b.Image != "" {
			kind := "path"
			if strings.Contains(b.Image, "://") {
				kind = "url"
			}
			x["image"] = args{"type": kind, "data": b.Image}
		}
		buttons = append(buttons, x)
	}
	n := -1
	closed, err := p.form(args{"type": "form", "title": m.Title, "content": m.Text, "buttons": buttons}, &n)
	if err != nil || closed || n < 0 || n >= len(m.Buttons) {
		return -1, err
	}
	return n, nil
}

// Ask shows a question with two buttons and reports whether they pressed the first.
func (p *Player) Ask(title, text, yes, no string) (bool, error) {
	var a bool
	_, err := p.form(args{"type": "modal", "title": title, "content": text, "button1": yes, "button2": no}, &a)
	return a, err
}

// Field is a line of a Form: a Label, Input, Toggle, Slider or Dropdown.
type Field interface{ field() args }

// Label is text; its answer is nil.
type Label struct{ Text string }

// Input is a box to type in; its answer is a string.
type Input struct{ Text, Placeholder, Default string }

// Toggle is a switch; its answer is a bool.
type Toggle struct {
	Text    string
	Default bool
}

// Slider picks a number; its answer is a float64.
type Slider struct {
	Text                    string
	Min, Max, Step, Default float64
}

// Dropdown picks one of Options; its answer is the option's place in the list, a float64.
type Dropdown struct {
	Text    string
	Options []string
	Default int
}

func (l Label) field() args { return args{"type": "label", "text": l.Text} }
func (i Input) field() args {
	return args{"type": "input", "text": i.Text, "placeholder": i.Placeholder, "default": i.Default}
}
func (t Toggle) field() args { return args{"type": "toggle", "text": t.Text, "default": t.Default} }
func (s Slider) field() args {
	if s.Step == 0 {
		s.Step = 1
	}
	return args{"type": "slider", "text": s.Text, "min": s.Min, "max": s.Max, "step": s.Step, "default": s.Default}
}
func (d Dropdown) field() args {
	return args{"type": "dropdown", "text": d.Text, "options": d.Options, "default": d.Default}
}

// ShowForm shows fields to fill in and waits for the answers, one for each field; nil when they
// closed it.
func (p *Player) ShowForm(title string, fields ...Field) ([]any, error) {
	content := []args{}
	for _, f := range fields {
		content = append(content, f.field())
	}
	var a []any
	closed, err := p.form(args{"type": "custom_form", "title": title, "content": content}, &a)
	if err != nil || closed {
		return nil, err
	}
	if len(a) != len(fields) {
		return nil, fmt.Errorf("the game answered %d of %d fields", len(a), len(fields))
	}
	return a, nil
}

func (p *Player) form(form, answer any) (closed bool, err error) {
	var r struct {
		Closed bool            `json:"closed"`
		Answer json.RawMessage `json:"answer"`
	}
	if err := p.b.do("proxy.form", args{"xuid": p.XUID, "form": form}, &r); err != nil {
		return false, err
	}
	if r.Closed {
		return true, nil
	}
	return false, json.Unmarshal(r.Answer, answer)
}

// Players are all the players on the network.
func (b *Beacon) Players() ([]*Player, error) {
	var r struct {
		Players []*Player `json:"players"`
	}
	err := b.do("proxy.players", args{}, &r)
	for _, p := range r.Players {
		p.b = b
	}
	return r.Players, err
}

// Player finds a player by name.
func (b *Beacon) Player(name string) (*Player, error) { return b.player(args{"name": name}) }

// PlayerByXUID finds a player by XUID.
func (b *Beacon) PlayerByXUID(xuid string) (*Player, error) { return b.player(args{"xuid": xuid}) }

func (b *Beacon) player(who args) (*Player, error) {
	var r struct {
		Player *Player `json:"player"`
	}
	if err := b.do("proxy.player", who, &r); err != nil {
		return nil, err
	}
	r.Player.b = b
	return r.Player, nil
}

// Broadcast sends every player lines of chat.
func (b *Beacon) Broadcast(lines ...string) error {
	return b.do("proxy.broadcast", args{"lines": lines}, nil)
}

// BroadcastTo sends lines to the players on one server.
func (b *Beacon) BroadcastTo(server string, lines ...string) error {
	return b.do("proxy.broadcast", args{"server": server, "lines": lines}, nil)
}

// Server is one of Beacon's servers.
type Server struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	// Transport is "nethernet", "raknet" or "tcp"; Forwarding is "beacon" or "endstone".
	Transport  string `json:"transport,omitempty"`
	Forwarding string `json:"forwarding,omitempty"`
	// Players is how many players are on it.
	Players int `json:"players,omitempty"`
	// JavaNative marks a server that speaks Java Edition itself.
	JavaNative bool `json:"java_native,omitempty"`
}

// Servers are Beacon's servers.
func (b *Beacon) Servers() ([]Server, error) {
	var r struct {
		Servers []Server `json:"servers"`
	}
	err := b.do("proxy.servers", args{}, &r)
	return r.Servers, err
}

// ServerUp asks a server whether it answers now.
func (b *Beacon) ServerUp(name string) (bool, error) {
	var r struct {
		Up bool `json:"up"`
	}
	err := b.do("proxy.server_up", args{"server": name}, &r)
	return r.Up, err
}

// AddServer adds a server until RemoveServer or Beacon's next start. Adding one again changes it.
func (b *Beacon) AddServer(s Server) error { return b.do("proxy.add_server", s, nil) }

// RemoveServer removes a server the plugin added. Players on it stay until they move.
func (b *Beacon) RemoveServer(name string) error {
	return b.do("proxy.remove_server", args{"name": name}, nil)
}

// Console runs a command of Beacon's console and returns what it says.
func (b *Beacon) Console(line string) ([]string, error) {
	var r struct {
		Lines []string `json:"lines"`
	}
	err := b.do("proxy.command", args{"line": line}, &r)
	return r.Lines, err
}

// Ban is Player.Ban for a player who may be offline. name is only for the list.
func (b *Beacon) Ban(xuid, name, reason string, d time.Duration) error {
	return b.do("proxy.ban", args{"xuid": xuid, "name": name, "reason": reason, "seconds": int64(d / time.Second)}, nil)
}

// Unban lifts a ban and reports whether there was one.
func (b *Beacon) Unban(xuid string) (bool, error) {
	var a struct {
		Was bool `json:"was_banned"`
	}
	err := b.do("proxy.unban", args{"xuid": xuid}, &a)
	return a.Was, err
}
