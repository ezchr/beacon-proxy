package main

import (
	"strings"
	"testing"
)

func TestParseOptions(t *testing.T) {
	for line, want := range map[string]options{
		"": {}, "-offline -debug": {offline: true, debug: true}, "--help": {help: true}, "-h": {help: true}, "-version": {version: true},
		"-login": {}, "-login token2.json -no-friend-accept": {}, "-debug -login token2.json": {debug: true},
	} {
		if got, err := parseOptions(strings.Fields(line)); err != nil || got != want {
			t.Errorf("%q: %+v, %v", line, got, err)
		}
	}
	for _, line := range []string{"-ofline", "offline", "start", "-offline x", "help me"} {
		if _, err := parseOptions(strings.Fields(line)); err == nil {
			t.Errorf("%q was accepted", line)
		}
	}
}
