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
	if decoded := DecodeEncodedKey(raw); decoded != nil {
		return decoded
	}
	return []byte(strings.TrimSpace(raw))
}

// DecodeEncodedKey refuses raw strings for the HTTP login signing key.
func DecodeEncodedKey(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if hexRe.MatchString(trimmed) && len(trimmed)%2 == 0 {
		decoded, _ := hex.DecodeString(trimmed) // matched the hex format above
		return decoded
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil
	}
	return decoded
}

func Mint(actorID uuid.UUID, key string, ttl time.Duration) (string, error) {
	now := time.Now()
	return MintForIdentity(actorID, actorID, DecodeKey(key), now, now.Add(ttl))
}

func MintForIdentity(actorID, identityID uuid.UUID, key []byte, issuedAt, expiresAt time.Time) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":                   identityID,
		"alkemio_actor_id":      actorID,
		"non_interactive_login": true,
		"iss":                   Issuer,
		"iat":                   issuedAt.Unix(),
		"exp":                   expiresAt.Unix(),
	}).SignedString(key)
}
