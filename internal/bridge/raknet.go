package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"time"

	"github.com/sandertv/go-raknet"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// Older games join by address over RakNet, on UDP at the port typed, and only from the Friends tab
// over NetherNet. While a plugin takes older versions, RakNet is answered on that port too, and
// such a player goes on exactly as one from the Friends tab does.

// StartRakNet listens for RakNet joins on the port of cfg.ListenAddress, until ctx is cancelled.
// It shares the port with NetherNet when nethernet-udp-port is the same. Call it after
// StartDirectIP.
func StartRakNet(ctx context.Context, cfg DirectIPConfig) error {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("src", "raknet")
	addr, err := net.ResolveTCPAddr("tcp", cfg.ListenAddress)
	if err != nil {
		return err
	}
	if cfg.Relay.Network == nil {
		return fmt.Errorf("raknet needs the relay's server list")
	}
	shared, err := openSharedPort(addr.Port, cfg.Relay.NetherNetIPv6)
	if err != nil {
		return err
	}
	packets := shared.rakNet()
	listener, err := raknet.ListenConfig{UpstreamPacketListener: upstream{packets}}.Listen(cfg.ListenAddress)
	if err != nil {
		_ = packets.Close()
		return err
	}
	motd := &serverListProvider{cfg: cfg, log: log}
	id := rand.Int64N(1 << 62)
	pong := func() {
		if !OtherVersionsTaken() {
			return // nothing is answered then (udpshare.go)
		}
		e := motd.entry(ctx)
		if h := pluginHooks(); h != nil {
			s := h.ServerList(ListEntry{Name: e.Name, Level: e.Level, Players: e.Players, MaxPlayers: e.MaxPlayers})
			e.Name, e.Level, e.Players, e.MaxPlayers = s.Name, s.Level, s.Players, s.MaxPlayers
		}
		// Protocol 0 ("any version", for the Friends tab) is one old games call outdated here.
		if e.Protocol == 0 {
			e.Protocol = protocol.CurrentProtocol
		}
		listener.PongData(pongData(e, id, addr.Port))
	}
	pong()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				pong()
			case <-ctx.Done():
				_ = listener.Close()
				_ = packets.Close()
				return
			}
		}
	}()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				if ctx.Err() == nil {
					log.Error("raknet listener stopped", "err", err)
				}
				return
			}
			conn, ok := c.(*raknet.Conn)
			if !ok {
				_ = c.Close()
				continue
			}
			log.Info("raknet connection accepted", "remote", conn.RemoteAddr())
			go handleNetwork(ctx, conn, false, cfg.Relay)
		}
	}()
	log.Info("raknet listening (older versions join by address)", "port", addr.Port)
	return nil
}

// upstream gives go-raknet the shared port's RakNet packets as its socket.
type upstream struct{ packets net.PacketConn }

func (u upstream) ListenPacket(string, string) (net.PacketConn, error) { return u.packets, nil }

// pongData is the server list entry as a RakNet ping is answered.
func pongData(e serverListEntry, id int64, port int) []byte {
	clean := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if c == ';' {
				b[i] = ','
			}
		}
		return string(b)
	}
	gameType := "Survival"
	switch e.GameType {
	case 1:
		gameType = "Creative"
	case 2:
		gameType = "Adventure"
	}
	return fmt.Appendf(nil, "MCPE;%s;%d;%s;%d;%d;%d;%s;%s;1;%d;%d;",
		clean(e.Name), e.Protocol, e.Version, e.Players, e.MaxPlayers, id, clean(e.Level), gameType, port, port)
}
