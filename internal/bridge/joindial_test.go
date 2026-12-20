package bridge

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

type pipeBackend struct{ net.Conn }

func (pipeBackend) ReadPacket() ([]byte, error) { return nil, errors.New("not read in this test") }

// fakeLink is an open backend link; started reports whether its StartGame has come.
func fakeLink(t *testing.T, server string, started bool) (*link, net.Conn) {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	l := &link{server: ServerConfig{Name: server}, conn: pipeBackend{a}, started: make(chan struct{}), closed: make(chan struct{})}
	if started {
		close(l.started)
	}
	return l, b
}

func dialTestSession() *switchSession {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &switchSession{ctx: ctx, cancel: cancel, log: discardLog()}
}

func waitClosed(t *testing.T, l *link, what string) {
	t.Helper()
	select {
	case <-l.closed:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: the backend link stayed open (a ghost player on the server)", what)
	}
}

// The player leaves on the pack screen after the first server already sent its StartGame: join
// returns early without taking the dial. The link must be closed, or the server keeps a half-joined
// player that refuses the next logins (a player was locked out of cpvp for 22 h).
func TestJoinDialClosedWhenJoinReturnsEarly(t *testing.T) {
	s := dialTestSession()
	l, _ := fakeLink(t, "cpvp", true)
	dialDone := make(chan struct{})
	jd := s.startJoinDial([]ServerConfig{{Name: "cpvp"}}, func(ServerConfig) (*link, error) {
		defer close(dialDone)
		return l, nil
	})
	<-dialDone
	func() {
		defer jd.release()
		// packScreen failed: "resource packs: client left"
	}()
	waitClosed(t, l, "join returned early")
}

// The same when the dial finishes only after join gave up.
func TestJoinDialClosedWhenDialFinishesLate(t *testing.T) {
	s := dialTestSession()
	l, _ := fakeLink(t, "cpvp", false)
	jd := s.startJoinDial([]ServerConfig{{Name: "cpvp"}}, func(ServerConfig) (*link, error) { return l, nil })
	jd.release()
	time.Sleep(20 * time.Millisecond)
	close(l.started)
	waitClosed(t, l, "late StartGame after join returned")
}

// The session ending while the server has not sent StartGame yet stops the dial at once.
func TestJoinDialStopsWhenSessionEnds(t *testing.T) {
	s := dialTestSession()
	l, _ := fakeLink(t, "cpvp", false)
	opened := 0
	jd := s.startJoinDial([]ServerConfig{{Name: "cpvp"}, {Name: "lobby"}}, func(ServerConfig) (*link, error) {
		opened++
		return l, nil
	})
	time.Sleep(20 * time.Millisecond)
	s.cancel(errors.New("client left"))
	waitClosed(t, l, "session ended")
	d := jd.take()
	if d.l != nil || d.err == nil {
		t.Fatalf("dial after the session ended: link %v err %v", d.l, d.err)
	}
	if opened != 1 {
		t.Fatalf("dialed %d servers after the session ended, want 1", opened)
	}
}

// A taken link is the caller's: release after take leaves it open.
func TestJoinDialTakenLinkKept(t *testing.T) {
	s := dialTestSession()
	l, _ := fakeLink(t, "cpvp", true)
	jd := s.startJoinDial([]ServerConfig{{Name: "cpvp"}}, func(ServerConfig) (*link, error) { return l, nil })
	d := jd.take()
	jd.release()
	if d.l != l {
		t.Fatal("wrong link taken")
	}
	select {
	case <-l.closed:
		t.Fatal("the taken link was closed")
	case <-time.After(50 * time.Millisecond):
	}
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
