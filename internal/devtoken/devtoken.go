// Package devtoken mints the dev/bench non-interactive HS256 token.
// ONE format for both servers: the old server's
// non-interactive-login strategy and the Go auth middleware accept the same
// claims AND the same key handling. Dev/bench tooling only — never used in
// production paths.
package devtoken

import (
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const Issuer = "alkemio-non-interactive-login"

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]+$`)

// DecodeKey mirrors the old server's key handling EXACTLY: the
// configured signing key is hex- or base64-encoded; the HMAC key is the
// DECODED bytes, never the raw string. Falls back to raw bytes only when the
// value is neither (dev convenience; the old server would reject such a key).
func DecodeKey(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if hexRe.MatchString(trimmed) && len(trimmed)%2 == 0 {
		if b, err := hex.DecodeString(trimmed); err == nil {
			return b
		}
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return b
	}
	return []byte(trimmed)
}

func Mint(actorID uuid.UUID, key string, ttl time.Duration) (string, error) {
	now := time.Now()
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":                   actorID,
		"alkemio_actor_id":      actorID,
		"non_interactive_login": true,
		"iss":                   Issuer,
		"iat":                   now.Unix(),
		"exp":                   now.Add(ttl).Unix(),
	}).SignedString(DecodeKey(key))
}
