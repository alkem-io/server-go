package http

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func TestWOPICredentialHasSeparateTypeAndExactIdentityClaims(t *testing.T) {
	ctx := context.Background()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := NewWOPITokenSigner("wopi", private, 8*time.Hour)
	require.NoError(t, err)
	verifier, err := NewWOPITokenVerifier(map[string]ed25519.PublicKey{"wopi": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	document := uuid.New()
	claims := app.WOPIClaims{Requester: uuid.New(), Effective: uuid.New(), Document: document, Operation: app.FileOperationRead, OperationResource: document}
	encoded, err := signer.SignWOPI(ctx, claims, now)
	require.NoError(t, err)
	actual, err := verifier.VerifyWOPI(ctx, encoded, now.Add(8*time.Hour-time.Second))
	require.NoError(t, err)
	claims.ExpiresAt = now.Add(8 * time.Hour).Unix()
	require.Equal(t, claims, actual)
	_, err = verifier.VerifyWOPI(ctx, encoded, now.Add(8*time.Hour))
	require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	uploadVerifier, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"wopi": public})
	require.NoError(t, err)
	_, err = uploadVerifier.VerifyUpload(ctx, encoded, now)
	require.ErrorIs(t, err, app.ErrInvalidUploadToken)
	base := jwt.MapClaims{"requester": claims.Requester, "effective": claims.Effective, "document": claims.Document, "operation": claims.Operation, "operation_resource": claims.OperationResource, "exp": claims.ExpiresAt}
	for _, alter := range []func(jwt.MapClaims){
		func(c jwt.MapClaims) { delete(c, "requester") },
		func(c jwt.MapClaims) { delete(c, "effective") },
		func(c jwt.MapClaims) { delete(c, "document") },
		func(c jwt.MapClaims) { delete(c, "operation") },
		func(c jwt.MapClaims) { delete(c, "operation_resource") },
		func(c jwt.MapClaims) { c["operation"] = "FILE_UPLOAD" },
		func(c jwt.MapClaims) { c["operation"] = nil },
		func(c jwt.MapClaims) { c["operation_resource"] = uuid.New() },
		func(c jwt.MapClaims) { c["operation_resource"] = uuid.Nil },
		func(c jwt.MapClaims) { delete(c, "exp") },
		func(c jwt.MapClaims) { c["actor_id"] = claims.Effective },
		func(c jwt.MapClaims) { c["requester"] = nil },
		func(c jwt.MapClaims) { c["document"] = false },
		func(c jwt.MapClaims) { c["document"] = uuid.Nil },
		func(c jwt.MapClaims) { c["exp"] = float64(claims.ExpiresAt) + 0.5 },
	} {
		payload := cloneUploadClaims(base)
		alter(payload)
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, payload)
		token.Header["typ"], token.Header["kid"] = wopiJWSMediaType, "wopi"
		malformed, signErr := token.SignedString(private)
		require.NoError(t, signErr)
		_, err = verifier.VerifyWOPI(ctx, malformed, now)
		require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	}
	for _, header := range []map[string]any{
		{"alg": "EdDSA", "typ": uploadJWSMediaType, "kid": "wopi"},
		{"alg": "EdDSA", "typ": wopiJWSMediaType, "kid": "unknown"},
		{"alg": "EdDSA", "typ": wopiJWSMediaType, "kid": "wopi", "extra": true},
	} {
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, base)
		token.Header = header
		malformed, signErr := token.SignedString(private)
		require.NoError(t, signErr)
		_, err = verifier.VerifyWOPI(ctx, malformed, now)
		require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	}
}

func TestWOPICredentialRejectsMisconfigurationAndCancelledRequests(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	for _, input := range []struct {
		kid string
		key ed25519.PrivateKey
		ttl time.Duration
	}{
		{"", private, time.Hour}, {"wopi", nil, time.Hour}, {"wopi", private, 0},
	} {
		_, err = NewWOPITokenSigner(input.kid, input.key, input.ttl)
		require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	}
	for _, keys := range []map[string]ed25519.PublicKey{nil, {"": public}, {"wopi": public[:31]}} {
		_, err = NewWOPITokenVerifier(keys)
		require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	}
	verifier, err := NewWOPITokenVerifier(map[string]ed25519.PublicKey{"wopi": public})
	require.NoError(t, err)
	_, err = verifier.SignWOPI(context.Background(), app.WOPIClaims{}, time.Now())
	require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	signer, err := NewWOPITokenSigner("wopi", private, time.Hour)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = signer.SignWOPI(ctx, app.WOPIClaims{}, time.Now())
	require.ErrorIs(t, err, context.Canceled)
	_, err = verifier.VerifyWOPI(ctx, "ignored", time.Now())
	require.ErrorIs(t, err, context.Canceled)
}

func TestWOPICredentialTTLComesFromConfiguration(t *testing.T) {
	for _, input := range []struct {
		value string
		want  time.Duration
	}{
		{"2h", 2 * time.Hour}, {"1s", time.Second},
	} {
		t.Setenv("WOPI_SESSION_TTL", input.value)
		ttl, err := config.DocumentSessionTTL()
		require.NoError(t, err)
		require.Equal(t, input.want, ttl)
		public, private, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		signer, err := NewWOPITokenSigner("wopi", private, ttl)
		require.NoError(t, err)
		verifier, err := NewWOPITokenVerifier(map[string]ed25519.PublicKey{"wopi": public})
		require.NoError(t, err)
		now := time.Unix(1800000000, 0)
		document := uuid.New()
		encoded, err := signer.SignWOPI(context.Background(), app.WOPIClaims{Requester: uuid.New(), Effective: uuid.New(), Document: document, Operation: app.FileOperationRead, OperationResource: document}, now)
		require.NoError(t, err)
		_, err = verifier.VerifyWOPI(context.Background(), encoded, now.Add(ttl))
		require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
	}
	for _, invalid := range []string{"", "invalid", "-1h", "999ms"} {
		t.Setenv("WOPI_SESSION_TTL", invalid)
		_, err := config.DocumentSessionTTL()
		require.Error(t, err)
	}
}
