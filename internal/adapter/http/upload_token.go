package http

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"mime"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const uploadJWSMediaType = "alkemio-upload+jwt"

type UploadTokenCodec struct{ fileTokenKeys }

func NewUploadTokenSigner(kid string, private ed25519.PrivateKey) (*UploadTokenCodec, error) {
	keys, ok := fileSigningKeys(kid, private)
	if !ok {
		return nil, fmt.Errorf("upload signing key: %w", app.ErrInvalidUploadToken)
	}
	keys.public = map[string]ed25519.PublicKey{kid: keys.private.Public().(ed25519.PublicKey)}
	return &UploadTokenCodec{fileTokenKeys: keys}, nil
}

func NewUploadTokenVerifier(keys map[string]ed25519.PublicKey) (*UploadTokenCodec, error) {
	material, ok := fileVerificationKeys(keys)
	if !ok {
		return nil, fmt.Errorf("upload verification keys: %w", app.ErrInvalidUploadToken)
	}
	return &UploadTokenCodec{fileTokenKeys: material}, nil
}

func (c *UploadTokenCodec) SignUpload(ctx context.Context, claims app.UploadClaims, now time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(c.private) != ed25519.PrivateKeySize {
		return "", app.ErrInvalidUploadToken
	}
	claims.ExpiresAt = now.Add(app.UploadTokenTTL).Unix()
	return signFileJWS(c.fileTokenKeys, uploadJWSMediaType, uploadWireClaims{UploadClaims: claims})
}

func (c *UploadTokenCodec) VerifyUpload(ctx context.Context, encoded string, now time.Time) (app.UploadClaims, error) {
	claims, err := c.VerifyPublishedUpload(ctx, encoded)
	if err != nil {
		return app.UploadClaims{}, err
	}
	if now.Unix() >= claims.ExpiresAt {
		return app.UploadClaims{}, app.ErrInvalidUploadToken
	}
	return claims, nil
}

// VerifyPublishedUpload verifies a Matrix completion grant against an already committed file.
// The file server checks expiry before it reads the first upload byte.
func (c *UploadTokenCodec) VerifyPublishedUpload(ctx context.Context, encoded string) (app.UploadClaims, error) {
	if err := ctx.Err(); err != nil {
		return app.UploadClaims{}, err
	}
	claims := &uploadWireClaims{}
	err := verifyFileJWS(encoded, claims, c.public, uploadJWSMediaType)
	if err != nil {
		return app.UploadClaims{}, app.ErrInvalidUploadToken
	}
	return claims.UploadClaims, nil
}

type uploadWireClaims struct {
	app.UploadClaims
	jwt.RegisteredClaims `json:"-"`
}

func (c *uploadWireClaims) UnmarshalJSON(data []byte) error {
	fields, err := app.DecodeStrictJSON(data, &c.UploadClaims, "file_id", "bucket", "owner", "requester", "effective", "attributed", "action", "max_size", "allowed_mime", "exp", "purpose", "destination", "display_name")
	if err != nil {
		return app.ErrInvalidUploadToken
	}
	for _, name := range []string{"file_id", "bucket", "owner", "requester", "effective", "attributed", "action", "max_size", "allowed_mime", "exp"} {
		value, exists := fields[name]
		if !exists || bytes.Equal(value, []byte("null")) {
			return app.ErrInvalidUploadToken
		}
	}
	for _, name := range []string{"purpose", "destination", "display_name"} {
		if value, present := fields[name]; present && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return app.ErrInvalidUploadToken
		}
	}
	if destination := c.Destination; destination != nil {
		if _, err := app.DecodeStrictJSON(fields["destination"], destination, "slot", "display_name", "sort_order", "alt", "aspect_ratio", "constraints"); err != nil {
			return app.ErrInvalidUploadToken
		}
	}
	return validUploadClaims(c.UploadClaims)
}

func validUploadClaims(claims app.UploadClaims) error {
	if claims.FileID == uuid.Nil || claims.Bucket == uuid.Nil || claims.Owner == uuid.Nil || claims.Requester == uuid.Nil || claims.Effective == uuid.Nil || claims.Attributed == uuid.Nil || claims.MaxSize < 0 || len(claims.AllowedMIME) == 0 {
		return app.ErrInvalidUploadToken
	}
	if !validUploadAction(claims) {
		return app.ErrInvalidUploadToken
	}
	for _, value := range claims.AllowedMIME {
		if _, _, err := mime.ParseMediaType(value); err != nil {
			return app.ErrInvalidUploadToken
		}
	}
	return nil
}

func validUploadAction(claims app.UploadClaims) bool {
	switch claims.Action {
	case app.UploadCreateAndAttach:
		return claims.Destination != nil && claims.Destination.Slot != "" && claims.Purpose == "" && claims.DisplayName == nil
	case app.UploadReplaceContent:
		return claims.Destination == nil && claims.Purpose == ""
	case app.UploadStageMedia:
		return claims.Destination == nil && claims.Purpose == app.MatrixUploadPurpose && claims.Owner == claims.Effective &&
			claims.Requester == claims.Effective && claims.DisplayName == nil
	default:
		return false
	}
}
