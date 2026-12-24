package proxy

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// SignEndstoneToken signs a login token for Endstone's [proxies.endgate] for a client that holds
// its own key: claims are the token's claims as the client made them (xid, xname, identity, and
// cpk, the client's own public key, which signs its client data and the encryption handshake).
// Beacon adds iat, exp and the player info claim and signs with the forwarding key, whose public
// half is the kid. The forwarding key never leaves Beacon: this is how plugins get logins signed.
func SignEndstoneToken(key *ecdsa.PrivateKey, claims map[string]json.RawMessage, address string, now time.Time) (string, error) {
	var cpk string
	if err := json.Unmarshal(claims["cpk"], &cpk); err != nil || cpk == "" {
		return "", errors.New("the claims have no cpk (the client's public key)")
	}
	var xid string
	if err := json.Unmarshal(claims["xid"], &xid); err != nil || xid == "" {
		return "", errors.New("the claims have no xid")
	}
	c := maps.Clone(claims)
	if _, ok := c["ipt"]; !ok {
		setClaim(c, "ipt", "PlayFab")
	}
	setClaim(c, "iat", now.Unix())
	setClaim(c, "exp", now.Add(time.Hour).Unix())
	setClaim(c, endstoneInfoClaim, struct {
		Version int    `json:"version"`
		Address string `json:"address"`
	}{1, address})
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Key: key, Algorithm: jose.ES384},
		&jose.SignerOptions{ExtraHeaders: map[jose.HeaderKey]any{"kid": EndstoneKeyID(&key.PublicKey)}})
	if err != nil {
		return "", err
	}
	sig, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return sig.CompactSerialize()
}
