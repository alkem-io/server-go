package http

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const wopiJWSMediaType = "alkemio-wopi+jwt"

type WOPITokenCodec struct {
	fileTokenKeys
	ttl time.Duration
}

func NewWOPITokenSigner(kid string, private ed25519.PrivateKey, ttl time.Duration) (*WOPITokenCodec, error) {
	keys, ok := fileSigningKeys(kid, private)
	if !ok || ttl < time.Second {
		return nil, fmt.Errorf("WOPI signing key: %w", app.ErrInvalidWOPIToken)
	}
	return &WOPITokenCodec{fileTokenKeys: keys, ttl: ttl}, nil
}

func NewWOPITokenVerifier(keys map[string]ed25519.PublicKey) (*WOPITokenCodec, error) {
	material, ok := fileVerificationKeys(keys)
	if !ok {
		return nil, fmt.Errorf("WOPI verification keys: %w", app.ErrInvalidWOPIToken)
	}
	return &WOPITokenCodec{fileTokenKeys: material}, nil
}

func (c *WOPITokenCodec) SignWOPI(ctx context.Context, claims app.WOPIClaims, now time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(c.private) != ed25519.PrivateKeySize {
		return "", app.ErrInvalidWOPIToken
	}
	claims.ExpiresAt = now.Add(c.ttl).Unix()
	return signFileJWS(c.fileTokenKeys, wopiJWSMediaType, wopiWireClaims{WOPIClaims: claims})
}

func (c *WOPITokenCodec) VerifyWOPI(ctx context.Context, encoded string, now time.Time) (app.WOPIClaims, error) {
	if err := ctx.Err(); err != nil {
		return app.WOPIClaims{}, err
	}
	claims := &wopiWireClaims{}
	if err := verifyFileJWS(encoded, claims, c.public, wopiJWSMediaType); err != nil || now.Unix() >= claims.WOPIClaims.ExpiresAt {
		return app.WOPIClaims{}, app.ErrInvalidWOPIToken
	}
	return claims.WOPIClaims, nil
}

type wopiWireClaims struct {
	app.WOPIClaims
	jwt.RegisteredClaims `json:"-"`
}

func (c *wopiWireClaims) UnmarshalJSON(data []byte) error {
	fields, err := app.DecodeStrictJSON(data, &c.WOPIClaims, "requester", "effective", "document", "operation", "operation_resource", "exp")
	if err != nil {
		return app.ErrInvalidWOPIToken
	}
	for _, key := range []string{"requester", "effective", "document", "operation", "operation_resource", "exp"} {
		value, ok := fields[key]
		if !ok || bytes.Equal(value, []byte("null")) {
			return app.ErrInvalidWOPIToken
		}
	}
	if !validWOPIClaims(c.WOPIClaims) {
		return app.ErrInvalidWOPIToken
	}
	return nil
}

func validWOPIClaims(claims app.WOPIClaims) bool {
	return claims.Document != uuid.Nil && claims.Requester != uuid.Nil && claims.Effective != uuid.Nil && claims.OperationResource == claims.Document && (claims.Operation == app.FileOperationRead || claims.Operation == app.FileOperationUpdateContent)
}
