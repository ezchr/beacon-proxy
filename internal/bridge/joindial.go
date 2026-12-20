package bridge

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// dialed is the outcome of a join's background dial: an open link that has its StartGame, or why
// no server took the player.
type dialed struct {
	l      *link
	server ServerConfig
	err    error
}

// joinDial is the first server's dial, run while the client is on the pack screen. Exactly one
// dialed is always sent on ch; whoever receives a link owns it and must close it or hand it on.
type joinDial struct {
	ch    chan dialed
	taken bool
}

// joinStartTimeout is how long a dialed server has to send its StartGame.
var joinStartTimeout = backendDialTimeout

// startJoinDial tries the servers in order in the background until one sends its StartGame.
// The session ending stops it and closes a link it has open.
func (s *switchSession) startJoinDial(order []ServerConfig, open func(ServerConfig) (*link, error)) *joinDial {
	j := &joinDial{ch: make(chan dialed, 1)}
	go func() {
		sent := false
		defer func() { // runs last, after a recovered panic too: release always gets its value
			if !sent {
				j.ch <- dialed{err: errors.New("join dial ended")}
			}
		}()
		defer s.recoverSession("join dial")
		var last error
		for _, server := range order {
			if s.ctx.Err() != nil {
				last = context.Cause(s.ctx)
				break
			}
			l, err := open(server)
			if err == nil {
				select {
				case <-l.started:
					sent = true
					j.ch <- dialed{l: l, server: server}
					return
				case <-l.closed:
					err = l.err
				case <-s.ctx.Done():
					l.close()
					err = context.Cause(s.ctx)
				case <-time.After(joinStartTimeout):
					l.close()
					err = errors.New("no StartGame")
				}
			}
			last = fmt.Errorf("%s: %w", server.Name, err)
			if s.ctx.Err() != nil {
				break
			}
			s.log.Info("network: could not join a server, trying the next", "server", server.Name, "err", err)
		}
		sent = true
		j.ch <- dialed{err: last}
	}()
	return j
}

// take waits for the dial's outcome; the caller owns the link it returns.
func (j *joinDial) take() dialed {
	j.taken = true
	return <-j.ch
}

// release closes the dial's link if join returned without taking it (the client left on the pack
// screen, a pack error). It does not wait: the dial may still be running.
func (j *joinDial) release() {
	if j.taken {
		return
	}
	j.taken = true
	go func() {
		if d := <-j.ch; d.l != nil {
			d.l.close()
		}
	}()
}
