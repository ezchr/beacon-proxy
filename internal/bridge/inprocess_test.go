package bridge

import (
	"bufio"
	"errors"
	"io"
	"net"
	"testing"
)

// socketPair is a plugin's end of a player connection and Beacon's.
func socketPair(p LocalPlayer) (client net.Conn, server LocalConn) {
	a, b := net.Pipe()
	return a, NewSocketConn(b, bufio.NewReader(b), p)
}

func TestSocketConnKeepsBatches(t *testing.T) {
	a, s := socketPair(LocalPlayer{Name: "Steve", Address: "203.0.113.5:5000"})
	c := NewSocketConn(a, bufio.NewReader(a), LocalPlayer{})
	go func() { _, _ = c.Write([]byte{1, 2, 3}); _, _ = c.Write([]byte{4}); _ = c.Close() }()
	if b, err := s.ReadPacket(); err != nil || len(b) != 3 {
		t.Fatalf("first batch %v %v", b, err)
	}
	if b, err := s.ReadPacket(); err != nil || len(b) != 1 || b[0] != 4 {
		t.Fatalf("second batch %v %v", b, err)
	}
	if _, err := s.ReadPacket(); !errors.Is(err, io.EOF) {
		t.Fatalf("after close: %v", err)
	}
	if s.RemoteAddr().String() != "203.0.113.5:5000" || javaPlayerOf(s).Name != "Steve" {
		t.Fatal("Beacon's end lost the player")
	}
	a, s = socketPair(LocalPlayer{})
	go func() { _, _ = a.Write([]byte{0xff, 0xff, 0xff, 0xff}) }()
	if _, err := s.ReadPacket(); err == nil {
		t.Fatal("a 4 GB batch was accepted")
	}
}

func TestInProcessPanicEndsOnlyThatPlayer(t *testing.T) {
	client, server := socketPair(LocalPlayer{Name: "Steve"})
	guardInProcess(server, nil, func() { panic("a bug in one player's session") })
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("the panicking player's connection stayed open")
	}
	// The process (this test) is still here, and another player is served normally.
	ran := false
	_, other := socketPair(LocalPlayer{})
	guardInProcess(other, nil, func() { ran = true })
	if !ran {
		t.Fatal("the next player was not served")
	}
}

func TestInProcessSessionRules(t *testing.T) {
	s := &switchSession{java: &LocalPlayer{JavaProxied: true}}
	for line, want := range map[string]bool{"/server b": true, "glist": true, "/SEND x a": true, "/ban x": false, "/mute x": false} {
		if got := s.leftToProxy(line); got != want {
			t.Errorf("behind Velocity, %q left to the proxy: %v, want %v", line, got, want)
		}
	}
	s.java.JavaProxied = false
	if s.leftToProxy("/server b") {
		t.Error("without a proxy, /server is Beacon's")
	}
	if (&switchSession{}).leftToProxy("/server b") {
		t.Error("a Bedrock player's /server is Beacon's")
	}
	if javaPlayerOf(&pipeOnly{}) != nil {
		t.Error("only in-process connections have a Java side")
	}
	handled, err := (&switchSession{}).javaMove(ServerConfig{Name: "crossfly", JavaNative: true})
	if handled || err != nil {
		t.Error("a Bedrock player's move to a java-native server is not a Java transfer")
	}
	moved := ""
	j := &switchSession{java: &LocalPlayer{JavaTransfer: func(a string) error { moved = a; return nil }}, log: discardLog()}
	if handled, err := j.javaMove(ServerConfig{Name: "crossfly", JavaNative: true, JavaAddress: "play.example.com:25566"}); !handled || err != nil || moved != "play.example.com:25566" {
		t.Errorf("java transfer: %v %v %q", handled, err, moved)
	}
	if handled, err := j.javaMove(ServerConfig{Name: "crossfly", JavaNative: true}); !handled || err == nil {
		t.Error("a java-native server without java-address must be refused for Java players")
	}
	if handled, _ := j.javaMove(ServerConfig{Name: "b"}); handled {
		t.Error("a Bedrock server is the relay's move")
	}
	order := withoutJavaNative([]ServerConfig{{Name: "a"}, {Name: "crossfly", JavaNative: true}, {Name: "b"}}, "")
	if len(order) != 2 || order[1].Name != "b" {
		t.Errorf("join order %v", order)
	}
}

type pipeOnly struct{}

