package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/ezchr/beacon-proxy/internal/bridge"
)

// runConsole reads commands typed into Beacon's console (stdin), like Velocity's console. It
// returns when stdin closes, which it is when Beacon runs as a service.
func runConsole(ctx context.Context, in io.Reader, stop context.CancelFunc, log *slog.Logger) {
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		if ctx.Err() != nil {
			return
		}
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		for _, line := range consoleCommand(fields, stop) {
			fmt.Println(line)
		}
	}
	log.Debug("console input closed")
}

// controlCommand runs an invites/friendadd console command through the control API's routes.
func controlCommand(fields []string) []string {
	if controlSrv == nil {
		return []string{"The control API is off, so invites and friend requests are too."}
	}
	var path string
	switch {
	case fields[0] == "invites" && len(fields) == 2 && (fields[1] == "start" || fields[1] == "stop" || fields[1] == "status"):
		path = "/invites/" + fields[1]
	case fields[0] == "friendadd" && len(fields) == 2 && (fields[1] == "stop" || fields[1] == "status"):
		path = "/friends/add/" + fields[1]
	case fields[0] == "friendadd" && len(fields) >= 2:
		path = "/friends/add/start?from=" + url.QueryEscape(strings.Join(fields[1:], " "))
	default:
		return []string{"Usage: invites start|stop|status   or   friendadd <server or world>|stop|status"}
	}
	rec := httptest.NewRecorder()
	controlSrv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
}

func consoleCommand(fields []string, stop context.CancelFunc) []string {
	network := pluginNetwork() // the relay's, or with -offline the plugins'
	switch strings.ToLower(strings.TrimPrefix(fields[0], "/")) {
	case "end", "stop", "shutdown":
		stop()
		return []string{"Shutting down."}
	case "glist":
		if network == nil {
			return []string{"glist needs mode = \"relay\"."}
		}
		return network.GList()
	case "send":
		if network == nil {
			return []string{"send needs mode = \"relay\"."}
		}
		if len(fields) != 3 {
			return []string{"Usage: send <player|all> <server>   (from a server: send current:<server> <server>)"}
		}
		moved, err := network.Send(fields[1], fields[2])
		if err != nil {
			return []string{err.Error()}
		}
		return []string{fmt.Sprintf("Moving %d player(s) to %s.", moved, fields[2])}
	case "broadcast":
		if listing == nil {
			return []string{"The Friends-tab listing switch is off: set listing-toggle = true under [broadcast]."}
		}
		if len(fields) >= 2 && (fields[1] == "on" || fields[1] == "off") {
			var err error
			if len(fields) >= 3 {
				err = listing.SetWorld(fields[2], fields[1] == "on")
			} else {
				err = listing.Set(fields[1] == "on")
			}
			if err != nil {
				return []string{err.Error()}
			}
		}
		var out []string
		for _, w := range listing.Worlds() {
			state := "listed in the Friends tab"
			if !listing.WorldOn(w) {
				state = "not listed"
			}
			out = append(out, fmt.Sprintf("%s: %s", w, state))
		}
		return out
	case "reload":
		return reloadConfig(strings.Join(fields[1:], " "))
	case "ban", "banip", "mute", "unban", "unbanip", "unmute", "banlist", "mutelist", "admin":
		if network == nil {
			return []string{fields[0] + " needs mode = \"relay\"."}
		}
		return network.Moderate(strings.Join(fields, " "))
	case "test":
		return testCommand(fields[1:])
	case "debug":
		return bridge.DebugCommand(strings.Join(fields[1:], " "))
	case "invites", "friendadd":
		return controlCommand(fields)
	case "help", "?":
		help := []string{
			"end                       stop Beacon",
			"glist                     players on every server",
			"send <player|all> <srv>   move players to a server",
			"broadcast [on|off]        show or hide the world in the Friends tab",
			"reload [plugins|<plugin>] reread beacon.toml; update plugins with a staged .new",
			"                          (plugins: restart all; <plugin>: restart that one)",
			"debug                     log packets to a file: type it for how",
			"ban <player> [time] [why] keep them out (30m, 12h, 7d, 4w; left out: no end)",
			"banip <player|ip> [time]  the same for an address",
			"mute <player> [time]      stop their chat",
			"unban, unbanip, unmute    lift one; banlist and mutelist show them",
			"admin add|remove <player> make or unmake a Beacon admin; admin list",
			"invites start|stop|status Xbox invites to the players beacon scrape found",
			"friendadd <from>|stop|status  friend requests to the players seen on <from>",
		}
		if offlineMode {
			help = append(help, strings.Split(testUsage, "\n")...)
		}
		return help
	}
	return []string{fmt.Sprintf("Unknown command %q. Type help.", fields[0])}
}
