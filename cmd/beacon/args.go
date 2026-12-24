package main

import (
	"fmt"
	"strings"
)

const usage = `Usage: beacon [options]          start Beacon in this folder (settings: beacon.toml)
       beacon <command> [...]

Options:
  -offline     run only the plugins, without signing in, to try them (docs/plugins.md)
  -debug       log more
  -version     print the version
  -h, -help    print this

Commands:
  accounts list|add <name>|remove <name>   the Xbox accounts that host your worlds
  scrape [server]                          collect players to invite (docs/scraper.md)
  worlds                                   the worlds the scraper account's friends have open
`

// options are the command line's, without a command.
type options struct {
	debug, offline, help, version bool
}

// parseOptions reads the command line; anything it doesn't know is an error, so that a typo never
// starts the real proxy. -login is the old "accounts add" (main).
func parseOptions(args []string) (o options, err error) {
	login := false
	for i, a := range args {
		switch strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-") {
		case "debug":
			o.debug = true
		case "offline":
			o.offline = true
		case "h", "help":
			o.help = true
		case "version":
			o.version = true
		case "login":
			login = true
		case "no-friend-accept":
		default:
			if !strings.HasPrefix(a, "-") && i > 0 && login && strings.HasSuffix(args[i-1], "-login") {
				continue // -login's file
			}
			return o, fmt.Errorf("unknown option %q", a)
		}
		if !strings.HasPrefix(a, "-") {
			return o, fmt.Errorf("unknown command %q", a)
		}
	}
	return o, nil
}
