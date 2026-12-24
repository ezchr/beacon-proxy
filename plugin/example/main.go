// Command example is a small Beacon plugin: /hub and /servers, a welcome, a first server for each
// edition, and a chat filter. Build it into Beacon's plugins folder next to its plugin.toml:
//
//	go build -o plugins/example/example ./plugin/example
//	cp plugin/example/plugin.toml plugins/example/
package main

import (
	"fmt"
	"strings"

	"github.com/ezchr/beacon-proxy/plugin"
)

// settings are [plugins.example] in beacon.toml.
type settings struct {
	Hub     string   `json:"hub"`
	Welcome string   `json:"welcome"`
	Java    string   `json:"java-first-server"`
	Blocked []string `json:"blocked-words"`
}

func main() {
	plugin.Main(func(b *plugin.Beacon) error {
		s := settings{Hub: "lobby", Welcome: "§aWelcome, %s!"}
		if err := b.Config(&s); err != nil {
			return err
		}

		b.OnJoin(func(p *plugin.Player) {
			p.Message(fmt.Sprintf(s.Welcome, p.Name))
		})
		b.OnChooseServer(func(e *plugin.ChooseServerEvent) {
			if e.Player.Edition == "java" && s.Java != "" {
				e.Server = s.Java
			}
		})
		b.OnChat(func(e *plugin.ChatEvent) {
			for _, w := range s.Blocked {
				if strings.Contains(strings.ToLower(e.Message), strings.ToLower(w)) {
					e.Cancelled = true
					e.Player.Message("§cPlease don't say that.")
					return
				}
			}
		})

		if err := b.Command(plugin.Command{Name: "servers", Description: "Pick a server", Run: func(c *plugin.Call) {
			list, err := b.Servers()
			if err != nil {
				c.Reply("§c" + err.Error())
				return
			}
			m := plugin.Menu{Title: "Servers", Text: "Where to?"}
			for _, x := range list {
				m.Buttons = append(m.Buttons, plugin.Button{Text: fmt.Sprintf("%s\n%d online", x.Name, x.Players)})
			}
			// Commands have a minute to answer, a menu may stay open longer.
			go func() {
				if i, err := c.Player.ShowMenu(m); err == nil && i >= 0 {
					send(c.Player, list[i].Name)
				}
			}()
		}}); err != nil {
			return err
		}
		return b.Command(plugin.Command{Name: "hub", Description: "Back to the hub", Aliases: []string{"lobby"},
			Run: func(c *plugin.Call) { send(c.Player, s.Hub) }})
	})
}

func send(p *plugin.Player, server string) {
	if err := p.Connect(server); err != nil {
		p.Message("§c" + err.Error())
	}
}
