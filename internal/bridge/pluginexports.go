package bridge

import (
	"fmt"
	"strings"
)

// SplitArguments splits a command line at its spaces, "quoted parts" kept whole.
func SplitArguments(line string) []string { return splitCommand(line) }

// ServerUp asks a server whether it answers.
func (n *Network) ServerUp(name string) (bool, error) {
	s := n.server(strings.TrimSpace(name))
	if s == nil {
		return false, fmt.Errorf("no server called %q", name)
	}
	return serverUp(*s), nil
}
