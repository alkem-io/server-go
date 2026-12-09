package http

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	"github.com/alkem-io/server-go/internal/app"
)

type fileTokenKeys struct {
	kid     string
	private ed25519.PrivateKey
	public  map[string]ed25519.PublicKey
}

func fileSigningKeys(kid string, private ed25519.PrivateKey) (fileTokenKeys, bool) {
	if kid == "" || len(private) != ed25519.PrivateKeySize {
		return fileTokenKeys{}, false
	}
	return fileTokenKeys{kid: kid, private: append(ed25519.PrivateKey(nil), private...)}, true
}
func fileVerificationKeys(keys map[string]ed25519.PublicKey) (fileTokenKeys, bool) {
	if len(keys) == 0 {
		return fileTokenKeys{}, false
	}
	material := fileTokenKeys{public: make(map[string]ed25519.PublicKey, len(keys))}
	for kid, key := range keys {
		if kid == "" || len(key) != ed25519.PublicKeySize {
			return fileTokenKeys{}, false
		}
		material.public[kid] = append(ed25519.PublicKey(nil), key...)
	}
	return material, true
}
func signFileJWS(keys fileTokenKeys, mediaType string, claims jwt.Claims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["typ"], token.Header["kid"] = mediaType, keys.kid
	return token.SignedString(keys.private)
}

func verifyFileJWS(encoded string, claims jwt.Claims, keys map[string]ed25519.PublicKey, mediaType string) error {
	header, _, ok := strings.Cut(encoded, ".")
	if !ok {
		return jwt.ErrTokenMalformed
	}
	rawHeader, err := base64.RawURLEncoding.Strict().DecodeString(header)
	if err != nil {
		return err
	}
	var protected map[string]any
	if _, err := app.DecodeStrictJSON(rawHeader, &protected, "alg", "typ", "kid"); err != nil {
		return err
	}
	_, err = jwt.ParseWithClaims(encoded, claims, func(token *jwt.Token) (any, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || token.Header["alg"] != "EdDSA" || token.Header["typ"] != mediaType {
			return nil, jwt.ErrTokenMalformed
		}
		key, ok := keys[kid]
		if !ok {
			return nil, jwt.ErrTokenMalformed
		}
		return key, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithStrictDecoding(), jwt.WithoutClaimsValidation())
	return err
}
