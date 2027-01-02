package xbl

import (
	"encoding/json"
	"strings"
	"testing"
)

// With protocol 0 the session must carry no protocol at all: games refuse a world that says 0.
func TestProtocolZeroIsLeftOut(t *testing.T) {
	b, err := json.Marshal(SessionCustomProperties{Version: "1.26.70"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"protocol"`) {
		t.Fatalf("protocol 0 was written: %s", b)
	}
	b, _ = json.Marshal(SessionCustomProperties{Protocol: 2259})
	if !strings.Contains(string(b), `"protocol":2259`) {
		t.Fatalf("the protocol is missing: %s", b)
	}
}
