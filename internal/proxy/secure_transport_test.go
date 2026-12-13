package proxy

import (
	"crypto/ecdsa"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// keyedPipe is a pipeConn whose transport proved a key, as a nethernet.Conn does with the identity
// assertion signed over its DTLS fingerprint.
type keyedPipe struct {
	*pipeConn
	key *ecdsa.PublicKey
}

func (k keyedPipe) PublicKey() *ecdsa.PublicKey { return k.key }

// startSecureRelay runs the client-facing login the way Beacon's player listeners do with
// nethernet-encryption off: handshake asked for, but skipped when the transport proved the key.
func startSecureRelay(conn packetReader) (*ProxyConn, chan error) {
	relay := NewProxyConn(conn, true)
	relay.SetAuthEnabled(false)
	relay.SetClientEncryption(true)
	relay.SetSkipEncryptionOnSecureTransport(true)
	done := make(chan error, 1)
	go func() { done <- relay.ReadLoop() }()
	return relay, done
}

// loginPlain sends RequestNetworkSettings and a Login signed by key, as the 26.70 client does
// before it sees whether a handshake follows.
func loginPlain(t *testing.T, conn *pipeConn, key *ecdsa.PrivateKey) *ProxyConn {
	t.Helper()
	client := NewProxyConn(conn, false)
	if err := client.WritePacket(&packet.RequestNetworkSettings{ClientProtocol: protocol.CurrentProtocol}); err != nil {
		t.Fatal(err)
	}
	pk, err := readOne(client)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.handleNetworkSettings(pk.(*packet.NetworkSettings)); err != nil {
		t.Fatal(err)
	}
	if err := client.WritePacket(&packet.Login{ClientProtocol: protocol.CurrentProtocol, ConnectionRequest: testLogin(key)}); err != nil {
		t.Fatal(err)
	}
	return client
}

func TestSecureTransportSkipsHandshake(t *testing.T) {
	relayEnd, clientEnd := newPipe()
	key := newKey(t)
	relay, done := startSecureRelay(keyedPipe{relayEnd, &key.PublicKey})
	client := loginPlain(t, clientEnd, key)
	if err := waitLogin(t, done); err != nil {
		t.Fatalf("login over a key-proving transport failed: %v", err)
	}
	if relay.EncryptionEnabled() || relay.IdentityData().XUID != testXUID {
		t.Fatalf("encrypted %v xuid %q", relay.EncryptionEnabled(), relay.IdentityData().XUID)
	}
	// The next thing the client reads is LoginSuccess in plain text: no ServerToClientHandshake
	// came before it, so the client never sends ClientToServerHandshake.
	if err := relay.WritePacket(&packet.PlayStatus{Status: packet.PlayStatusLoginSuccess}); err != nil {
		t.Fatal(err)
	}
	pk, err := readOne(client)
	if err != nil {
		t.Fatal(err)
	}
	if status, ok := pk.(*packet.PlayStatus); !ok || status.Status != packet.PlayStatusLoginSuccess {
		t.Fatalf("client read %#v, want PlayStatus LoginSuccess", pk)
	}
}

func TestSecureTransportRejectsReplayedLogin(t *testing.T) {
	relayEnd, clientEnd := newPipe()
	// The transport proved the replayer's own key; the login is someone else's.
	_, done := startSecureRelay(keyedPipe{relayEnd, &newKey(t).PublicKey})
	loginPlain(t, clientEnd, newKey(t))
	if err := waitLogin(t, done); err == nil {
		t.Fatal("a login signed for another key was accepted")
	}
}

func TestSecureTransportKeyCheckedWithHandshakeToo(t *testing.T) {
	relayEnd, clientEnd := newPipe()
	relay := NewProxyConn(keyedPipe{relayEnd, &newKey(t).PublicKey}, true)
	relay.SetAuthEnabled(false)
	relay.SetClientEncryption(true)
	done := make(chan error, 1)
	go func() { done <- relay.ReadLoop() }()
	loginPlain(t, clientEnd, newKey(t))
	if err := waitLogin(t, done); err == nil {
		t.Fatal("a login whose key the transport did not prove was accepted")
	}
}

func TestNoTransportKeyKeepsHandshake(t *testing.T) {
	relayEnd, clientEnd := newPipe()
	relay, done := startSecureRelay(relayEnd) // plain pipe: no proven key
	key := newKey(t)
	if _, err := join(clientEnd, key, key); err != nil {
		t.Fatalf("no handshake offered without a transport key: %v", err)
	}
	if err := waitLogin(t, done); err != nil {
		t.Fatal(err)
	}
	if !relay.EncryptionEnabled() {
		t.Fatal("handshake skipped although the transport proved no key")
	}
}
