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

const collabJWSMediaType = "alkemio-collab+jwt"

type CollabTokenCodec struct {
	fileTokenKeys
	ttl time.Duration
}

func NewCollabTokenSigner(kid string, private ed25519.PrivateKey, ttl time.Duration) (*CollabTokenCodec, error) {
	keys, ok := fileSigningKeys(kid, private)
	if !ok || ttl < time.Second {
		return nil, fmt.Errorf("collab signing key: %w", app.ErrInvalidCollabToken)
	}
	return &CollabTokenCodec{fileTokenKeys: keys, ttl: ttl}, nil
}

func NewCollabTokenVerifier(keys map[string]ed25519.PublicKey) (*CollabTokenCodec, error) {
	material, ok := fileVerificationKeys(keys)
	if !ok {
		return nil, fmt.Errorf("collab verification keys: %w", app.ErrInvalidCollabToken)
	}
	return &CollabTokenCodec{fileTokenKeys: material}, nil
}

func (c *CollabTokenCodec) SignCollab(ctx context.Context, claims app.CollabClaims, now time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	claims.ExpiresAt = now.Add(c.ttl).Unix()
	if len(c.private) != ed25519.PrivateKeySize {
		return "", app.ErrInvalidCollabToken
	}
	return signFileJWS(c.fileTokenKeys, collabJWSMediaType, collabWireClaims{CollabClaims: claims})
}

func (c *CollabTokenCodec) VerifyCollab(ctx context.Context, encoded string, now time.Time) (app.CollabClaims, error) {
	if err := ctx.Err(); err != nil {
		return app.CollabClaims{}, err
	}
	claims := &collabWireClaims{}
	if err := verifyFileJWS(encoded, claims, c.public, collabJWSMediaType); err != nil || now.Unix() >= claims.CollabClaims.ExpiresAt {
		return app.CollabClaims{}, app.ErrInvalidCollabToken
	}
	return claims.CollabClaims, nil
}

type collabWireClaims struct {
	app.CollabClaims
	jwt.RegisteredClaims `json:"-"`
}

func (c *collabWireClaims) UnmarshalJSON(raw []byte) error {
	fields, err := app.DecodeStrictJSON(raw, &c.CollabClaims, "document", "requester", "effective", "role", "operation", "operation_resource", "room", "exp")
	if err != nil {
		return app.ErrInvalidCollabToken
	}
	for _, key := range []string{"document", "requester", "effective", "role", "operation", "operation_resource", "room", "exp"} {
		if len(fields[key]) == 0 || bytes.Equal(fields[key], []byte("null")) {
			return app.ErrInvalidCollabToken
		}
	}
	if !validCollabClaims(c.CollabClaims) {
		return app.ErrInvalidCollabToken
	}
	return nil
}

func validCollabClaims(claims app.CollabClaims) bool {
	session := claims.Role == "view" && claims.Operation == app.FileOperationRead || claims.Role == "edit" && claims.Operation == app.FileOperationUpdateContent
	room := claims.Room == app.CollabRoom{Mode: "multi"} || claims.Room == app.CollabRoom{Mode: "single", Reason: "MULTI_USER_NOT_ENTITLED"}
	return room && claims.Document != uuid.Nil && claims.Requester != uuid.Nil && claims.Effective != uuid.Nil && claims.ExpiresAt > 0 && claims.OperationResource == claims.Document && session
}
