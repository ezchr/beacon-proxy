package bridge

import (
	"crypto/ecdsa"
	"log/slog"
	"sync"
)

var endstoneKeyOnce struct {
	sync.Once
	key *ecdsa.PrivateKey
	err error
}

// EndstoneKey is Beacon's forwarding key for forwarding = "endstone" (endstone-forwarding.key in
// the run folder), made the first time anything needs it. The relay and plugins share it.
func EndstoneKey(log *slog.Logger) (*ecdsa.PrivateKey, error) {
	endstoneKeyOnce.Do(func() {
		if log == nil {
			log = slog.Default()
		}
		endstoneKeyOnce.key, endstoneKeyOnce.err = loadEndstoneKey(endstoneKeyFile, endstonePublicFile, log)
	})
	return endstoneKeyOnce.key, endstoneKeyOnce.err
}
