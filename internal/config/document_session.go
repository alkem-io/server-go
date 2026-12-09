package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

func DocumentSessionTTL() (time.Duration, error) {
	return parseSessionDuration("WOPI_SESSION_TTL", os.Getenv("WOPI_SESSION_TTL"))
}

func parseSessionDuration(name, value string) (time.Duration, error) {
	ttl, err := time.ParseDuration(value)
	if err != nil || ttl < time.Second {
		return 0, logging.Diagnostic(name + " must be at least one second")
	}
	return ttl, nil
}

func WOPIPublicKeys() (map[string]ed25519.PublicKey, error) {
	return filePublicKeys("WOPI_PUBLIC_KEYS")
}

func filePublicKeys(name string) (map[string]ed25519.PublicKey, error) {
	var encoded map[string]string
	if err := json.Unmarshal([]byte(os.Getenv(name)), &encoded); err != nil {
		return nil, logging.Diagnostic("invalid " + name).Annotate(fmt.Errorf("%s: %w", name, err))
	}
	if len(encoded) == 0 {
		return nil, logging.Diagnostic(name + " must contain dedicated keys")
	}
	keys := make(map[string]ed25519.PublicKey, len(encoded))
	for kid, value := range encoded {
		key, err := base64.StdEncoding.DecodeString(value)
		if err != nil || kid == "" || len(key) != ed25519.PublicKeySize {
			return nil, logging.Diagnostic(name + " requires named base64 Ed25519 public keys")
		}
		keys[kid] = ed25519.PublicKey(key)
	}
	return keys, nil
}
