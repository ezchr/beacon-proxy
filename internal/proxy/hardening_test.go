package proxy

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// memConn hands out the batches in in and keeps those written.
type memConn struct {
	net.Conn
	in  [][]byte
	mu  sync.Mutex
	out [][]byte
}

func (c *memConn) ReadPacket() ([]byte, error) {
	if len(c.in) == 0 {
		return nil, io.EOF
	}
	b := c.in[0]
	c.in = c.in[1:]
	return b, nil
}
func (c *memConn) Read([]byte) (int, error) { return 0, io.EOF }
func (c *memConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.out = append(c.out, bytes.Clone(b))
	return len(b), nil
}
func (c *memConn) Close() error { return nil }

// A client's batch may hold only so many packets, and unpack to only so much, before and after the
// network settings; a server's may be larger.
func TestClientBatchLimits(t *testing.T) {
	batch := func(n int) [][]byte {
		pks := make([][]byte, n)
		for i := range pks {
			pks[i] = []byte{1}
		}
		return pks
	}
	encode := func(pks [][]byte) []byte {
		c := &memConn{}
		e := packet.NewEncoder(c)
		e.EnableCompression(DefaultCompression, 0)
		if err := e.Encode(pks); err != nil {
			t.Fatal(err)
		}
		return c.out[0]
	}
	many := encode(batch(5000))
	big := encode([][]byte{make([]byte, maxClientBatch+1)})
	client := func(b []byte) error {
		c := NewProxyConn(&memConn{in: [][]byte{b}}, true)
		if err := c.handleRequestNetworkSettings(&packet.RequestNetworkSettings{ClientProtocol: SupportedProtocols()[0]}); err != nil {
			t.Fatal(err)
		}
		_, err := c.dec.Decode()
		return err
	}
	if client(many) == nil {
		t.Error("a client's batch of 5000 packets was taken")
	}
	if client(big) == nil {
		t.Error("a client's batch over the size limit was taken")
	}
	if err := client(encode(batch(100))); err != nil {
		t.Errorf("a normal batch was refused: %v", err)
	}
	s := NewProxyConn(&memConn{in: [][]byte{many}}, false)
	if err := s.handleNetworkSettings(&packet.NetworkSettings{CompressionAlgorithm: DefaultCompression.EncodeCompression()}); err != nil {
		t.Fatal(err)
	}
	if pks, err := s.dec.Decode(); err != nil || len(pks) != 5000 {
		t.Errorf("a server's large batch: %d packets, %v", len(pks), err)
	}
}

// Packets written from several goroutines keep their own ids and the encryption counter in step.
func TestConcurrentWrites(t *testing.T) {
	key := [32]byte{1, 2, 3}
	conn := &memConn{}
	c := NewProxyConn(conn, false)
	c.enc.EnableEncryption(key)
	const n = 300
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range n {
				_ = c.WritePacket(&packet.SetTime{Time: 5})
			}
		}()
	}
	wg.Wait()
	dec := packet.NewDecoder(&memConn{in: conn.out})
	dec.EnableEncryption(key)
	for i := range 4 * n {
		pks, err := dec.Decode()
		if err != nil {
			t.Fatalf("batch %d: %v", i, err)
		}
		if d, err := ParseData(pks[0]); err != nil || d.h.PacketID != packet.IDSetTime {
			t.Fatalf("batch %d: wrong packet, %v", i, err)
		}
	}
}

func TestProvedKey(t *testing.T) {
	a, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	b, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	c := &ProxyConn{}
	if c.ProvedKey(&a.PublicKey) || c.ProvedKey(nil) {
		t.Error("a key counts as proved on a connection that proved none")
	}
	c.loginKey = &a.PublicKey
	if !c.ProvedKey(&a.PublicKey) || c.ProvedKey(&b.PublicKey) {
		t.Error("only the connection's own key is proved")
	}
}
