package proxy

import (
	"crypto/ecdsa"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

// ParseLoginRequest reads and verifies a login request (a split-screen player's SubClientLogin), as
// the connection's own Login was. A guest without an account of its own (AuthResult.Guest) is signed
// with the main player's token; client data fields it leaves out are the main player's.
func (c *ProxyConn) ParseLoginRequest(request []byte) (login.IdentityData, login.ClientData, login.AuthResult, error) {
	return login.ParseSubClient(request, c.oidcVerifier, c.clientData)
}

// ProvedKey reports whether key is the one this connection proved it holds. A split-screen login
// carries only a signed token, and any server a player joined has a copy of theirs: only one bound to
// this connection's own key says who is playing.
func (c *ProxyConn) ProvedKey(key *ecdsa.PublicKey) bool {
	return key != nil && c.loginKey != nil && c.loginKey.Equal(key)
}
