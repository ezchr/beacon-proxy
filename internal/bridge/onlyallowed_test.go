package bridge

import "testing"

func TestFirstAllows(t *testing.T) {
	order := []ServerConfig{{Name: "pvp"}, {Name: "cpvp", Allowed: []string{"1"}}}
	cases := []struct {
		first, xuid string
		want        bool
	}{
		{"cpvp", "1", true},
		{"CPVP", "2", false}, // not on the list: refused, never sent on to pvp
		{"pvp", "2", true},   // no list: everyone
		{"gone", "2", true},  // unknown server: the normal join order applies
		{"", "2", true},      // no server set: the first in the join order (pvp)
	}
	for _, c := range cases {
		if got := firstAllows(order, c.first, c.xuid); got != c.want {
			t.Errorf("firstAllows(%q, %q) = %v, want %v", c.first, c.xuid, got, c.want)
		}
	}
	if firstAllows([]ServerConfig{{Name: "cpvp", Allowed: []string{"1"}}}, "", "2") {
		t.Error("empty first with a closed first server allowed")
	}
}
