package bridge

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// One UDP port can carry both NetherNet (what players play over) and RakNet (what older games
// join by address over, raknet.go): their packets never look alike. sharedPort binds the port on
// each of the machine's addresses; whoever reads a socket gets what is not RakNet's, and RakNet's
// packets go to the port's RakNet queue on the way.

type sharedPort struct {
	sockets []*sharedSocket
	rak     atomic.Pointer[rakPackets] // nil: nobody takes RakNet on this port
}

type sharedSocket struct {
	*net.UDPConn
	port     *sharedPort
	loopback bool
	// claimed: the ICE mux reads this socket. Otherwise RakNet drains it itself.
	claimed atomic.Bool
}

var (
	sharedPortMu sync.Mutex
	sharedPorts  = map[int]*sharedPort{}
)

// openSharedPort binds port on every address of the machine, once for the life of the process.
func openSharedPort(port int, ipv6 bool) (*sharedPort, error) {
	sharedPortMu.Lock()
	defer sharedPortMu.Unlock()
	if p, ok := sharedPorts[port]; ok {
		return p, nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	p := &sharedPort{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP
			network := "udp4"
			if ip.To4() == nil {
				if !ipv6 || ip.IsLinkLocalUnicast() {
					continue
				}
				network = "udp6"
			}
			c, err := net.ListenUDP(network, &net.UDPAddr{IP: ip, Port: port})
			if err != nil {
				for _, s := range p.sockets {
					_ = s.UDPConn.Close()
				}
				return nil, fmt.Errorf("listen on udp %s: %w", net.JoinHostPort(ip.String(), fmt.Sprint(port)), err)
			}
			p.sockets = append(p.sockets, &sharedSocket{UDPConn: c, port: p, loopback: ip.IsLoopback()})
		}
	}
	if len(p.sockets) == 0 {
		return nil, fmt.Errorf("no address to listen on udp port %d", port)
	}
	sharedPorts[port] = p
	return p, nil
}

// ReadFromAddrPort returns the next packet that isn't RakNet's.
func (s *sharedSocket) ReadFromAddrPort(b []byte) (int, netip.AddrPort, error) {
	for {
		n, addr, err := s.UDPConn.ReadFromUDPAddrPort(b)
		if err != nil || !isRakNet(b[:n]) {
			return n, addr, err
		}
		if r := s.port.rak.Load(); r != nil {
			r.put(s, b[:n], addr)
		}
	}
}

// WriteToAddrPort is with ReadFromAddrPort what the ICE mux uses to read without allocating.
func (s *sharedSocket) WriteToAddrPort(b []byte, addr netip.AddrPort) (int, error) {
	return s.UDPConn.WriteToUDPAddrPort(b, addr)
}

// ReadFrom is ReadFromAddrPort for net.PacketConn.
func (s *sharedSocket) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := s.ReadFromAddrPort(b)
	if err != nil {
		return n, nil, err
	}
	return n, net.UDPAddrFromAddrPort(addr), nil
}

var rakNetMagic = []byte{0x00, 0xff, 0xff, 0x00, 0xfe, 0xfe, 0xfe, 0xfe, 0xfd, 0xfd, 0xfd, 0xfd, 0x12, 0x34, 0x56, 0x78}

// isRakNet reports whether a packet is RakNet's. A session's datagrams, acks and naks have the top
// bit set, which STUN (first byte 0 to 3) and DTLS (20 to 63) never do; what comes before a
// session carries RakNet's magic.
func isRakNet(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	if p[0]&0x80 != 0 {
		return true
	}
	switch p[0] {
	case 0x01, 0x02: // unconnected ping: id, time, magic
		return len(p) >= 25 && bytes.Equal(p[9:25], rakNetMagic)
	case 0x05, 0x07: // open connection requests: id, magic
		return len(p) >= 17 && bytes.Equal(p[1:17], rakNetMagic)
	}
	return false
}

// rakPackets is the RakNet half of a shared port, as the one socket go-raknet listens on.
type rakPackets struct {
	port *sharedPort
	in   chan rakPacket
	done chan struct{}
	once sync.Once

	mu sync.Mutex
	// routes is which of the port's sockets each address last wrote to: answers leave from it.
	routes map[netip.AddrPort]*sharedSocket
}

type rakPacket struct {
	data []byte
	addr netip.AddrPort
}

// maxRoutes bounds routes against made-up source addresses. Starting over is harmless: the next
// packet from an address puts its route back.
const maxRoutes = 8192

// rakNet makes the port's RakNet queue and starts reading the sockets nothing else reads.
func (p *sharedPort) rakNet() *rakPackets {
	r := &rakPackets{port: p, in: make(chan rakPacket, 4096), done: make(chan struct{}), routes: map[netip.AddrPort]*sharedSocket{}}
	p.rak.Store(r)
	for _, s := range p.sockets {
		if s.claimed.Load() {
			continue
		}
		go func() {
			b := make([]byte, 2048)
			for {
				// What isn't RakNet's has no reader here and is dropped.
				if _, _, err := s.ReadFromAddrPort(b); err != nil {
					select {
					case <-r.done:
						return
					default:
						time.Sleep(10 * time.Millisecond) // e.g. Windows reporting a closed peer
					}
				}
			}
		}()
	}
	return r
}

func (r *rakPackets) put(s *sharedSocket, b []byte, addr netip.AddrPort) {
	// Only while a plugin takes older versions: without one nobody could join over RakNet.
	if !OtherVersionsTaken() {
		return
	}
	addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	r.mu.Lock()
	if len(r.routes) >= maxRoutes {
		clear(r.routes)
	}
	r.routes[addr] = s
	r.mu.Unlock()
	select {
	case r.in <- rakPacket{data: bytes.Clone(b), addr: addr}:
	default: // full: dropped, as a socket buffer would
	}
}

func (r *rakPackets) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case p := <-r.in:
		return copy(b, p.data), net.UDPAddrFromAddrPort(p.addr), nil
	case <-r.done:
		return 0, nil, net.ErrClosed
	}
}

func (r *rakPackets) WriteTo(b []byte, addr net.Addr) (int, error) {
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, net.InvalidAddrError("not a udp address")
	}
	to := udp.AddrPort()
	to = netip.AddrPortFrom(to.Addr().Unmap(), to.Port())
	r.mu.Lock()
	s := r.routes[to]
	r.mu.Unlock()
	if s == nil {
		return len(b), nil // forgotten: the next packet from there brings the route back
	}
	return s.UDPConn.WriteToUDPAddrPort(b, to)
}

// Close stops RakNet on the port. The sockets stay, for NetherNet.
func (r *rakPackets) Close() error {
	r.once.Do(func() {
		r.port.rak.CompareAndSwap(r, nil)
		close(r.done)
	})
	return nil
}

func (r *rakPackets) LocalAddr() net.Addr              { return r.port.sockets[0].LocalAddr() }
func (r *rakPackets) SetDeadline(time.Time) error      { return nil }
func (r *rakPackets) SetReadDeadline(time.Time) error  { return nil }
func (r *rakPackets) SetWriteDeadline(time.Time) error { return nil }
