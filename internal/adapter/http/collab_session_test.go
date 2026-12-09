package http

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestCollabSessionRoleIdentityExpiryAndProtocolIsolation(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := NewCollabTokenSigner("collab", private, 2*time.Minute)
	require.NoError(t, err)
	verifier, err := NewCollabTokenVerifier(map[string]ed25519.PublicKey{"collab": public})
	require.NoError(t, err)
	wopi, err := NewWOPITokenVerifier(map[string]ed25519.PublicKey{"collab": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	for _, session := range []struct {
		role      string
		operation app.FileOperation
		room      app.CollabRoom
	}{{"edit", app.FileOperationUpdateContent, app.CollabRoom{Mode: "multi"}},
		{"view", app.FileOperationRead, app.CollabRoom{Mode: "single", Reason: "MULTI_USER_NOT_ENTITLED"}}} {
		claims := app.CollabClaims{Document: uuid.New(), Requester: uuid.New(), Effective: uuid.New(), Role: session.role, Operation: session.operation,
			Room: session.room}
		claims.OperationResource = claims.Document
		encoded, err := signer.SignCollab(context.Background(), claims, now)
		require.NoError(t, err)
		actual, err := verifier.VerifyCollab(context.Background(), encoded, now.Add(119*time.Second))
		require.NoError(t, err)
		claims.ExpiresAt = now.Add(2 * time.Minute).Unix()
		require.Equal(t, claims, actual)
		_, err = verifier.VerifyCollab(context.Background(), encoded, now.Add(2*time.Minute))
		require.ErrorIs(t, err, app.ErrInvalidCollabToken)
		_, err = wopi.VerifyWOPI(context.Background(), encoded, now)
		require.ErrorIs(t, err, app.ErrInvalidWOPIToken)
		parts := strings.Split(encoded, ".")
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		require.Len(t, fields, 8)
		require.Equal(t, map[string]any{"mode": session.room.Mode}, map[string]any{"mode": fields["room"].(map[string]any)["mode"]},
			"the room-mode claim is on the wire")
	}
}

func TestCollabSessionRejectsSignedInvalidClaims(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	verifier, err := NewCollabTokenVerifier(map[string]ed25519.PublicKey{"collab": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	document := uuid.New()
	base := jwt.MapClaims{"document": document, "requester": uuid.New(), "effective": uuid.New(), "role": "edit", "operation": app.FileOperationUpdateContent, "operation_resource": document,
		"room": map[string]any{"mode": "multi"}, "exp": now.Unix() + 120}
	sign := func(claims jwt.MapClaims, mediaType, kid string) string {
		t.Helper()
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		token.Header["typ"], token.Header["kid"] = mediaType, kid
		encoded, err := token.SignedString(private)
		require.NoError(t, err)
		return encoded
	}
	for _, key := range []string{"document", "requester", "effective", "role", "operation", "operation_resource", "room", "exp"} {
		for _, missing := range []bool{true, false} {
			claims := cloneUploadClaims(base)
			if missing {
				delete(claims, key)
			} else {
				claims[key] = nil
			}
			_, err := verifier.VerifyCollab(context.Background(), sign(claims, collabJWSMediaType, "collab"), now)
			require.ErrorIs(t, err, app.ErrInvalidCollabToken, key)
		}
	}
	for _, bad := range []struct {
		key   string
		value any
	}{
		{"requester", uuid.Nil}, {"effective", uuid.Nil}, {"document", uuid.Nil}, {"document", "not-uuid"}, {"role", "admin"}, {"role", "EDIT"}, {"role", 7}, {"exp", now.Unix()}, {"exp", 1800000120.5}, {"unknown", true}, {"operation", "FILE_UPLOAD"}, {"operation", "DELETE"}, {"operation_resource", uuid.Nil}, {"operation_resource", uuid.New()},
		{"room", map[string]any{"mode": "single"}}, {"room", map[string]any{"mode": "multi", "reason": "MULTI_USER_NOT_ENTITLED"}},
		{"room", map[string]any{"mode": "shared"}}, {"room", "multi"},
	} {
		claims := cloneUploadClaims(base)
		claims[bad.key] = bad.value
		_, err := verifier.VerifyCollab(context.Background(), sign(claims, collabJWSMediaType, "collab"), now)
		require.ErrorIs(t, err, app.ErrInvalidCollabToken)
	}
	for _, encoded := range []string{sign(base, wopiJWSMediaType, "collab"), sign(base, collabJWSMediaType, "other"), sign(base, collabJWSMediaType, "collab") + "x", "a.b.c"} {
		_, err := verifier.VerifyCollab(context.Background(), encoded, now)
		require.ErrorIs(t, err, app.ErrInvalidCollabToken)
	}
}

func TestCollabSessionRejectsContradictoryRoleAndOperation(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	verifier, err := NewCollabTokenVerifier(map[string]ed25519.PublicKey{"collab": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	for _, session := range []struct {
		role      string
		operation app.FileOperation
	}{{"edit", app.FileOperationRead}, {"view", app.FileOperationUpdateContent}} {
		t.Run("signed_"+session.role, func(t *testing.T) {
			document, actor := uuid.New(), uuid.New()
			token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"document": document, "requester": actor, "effective": actor, "role": session.role, "operation": session.operation, "operation_resource": document, "room": map[string]any{"mode": "multi"}, "exp": now.Add(time.Minute).Unix()})
			token.Header["typ"], token.Header["kid"] = collabJWSMediaType, "collab"
			encoded, err := token.SignedString(private)
			require.NoError(t, err)
			_, err = verifier.VerifyCollab(context.Background(), encoded, now)
			require.ErrorIs(t, err, app.ErrInvalidCollabToken)
		})
	}
}

func TestCollabSessionRejectsInvalidSigningAndVerificationConfiguration(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	for _, setup := range []struct {
		kid string
		key ed25519.PrivateKey
		ttl time.Duration
	}{{"", private, time.Minute}, {"collab", private[:31], time.Minute}, {"collab", private, 0}} {
		_, err := NewCollabTokenSigner(setup.kid, setup.key, setup.ttl)
		require.ErrorIs(t, err, app.ErrInvalidCollabToken)
	}
	for _, keys := range []map[string]ed25519.PublicKey{nil, {"": public}, {"collab": public[:31]}} {
		_, err := NewCollabTokenVerifier(keys)
		require.ErrorIs(t, err, app.ErrInvalidCollabToken)
	}
	signer, err := NewCollabTokenSigner("collab", private, time.Minute)
	require.NoError(t, err)
	verifier, err := NewCollabTokenVerifier(map[string]ed25519.PublicKey{"collab": public})
	require.NoError(t, err)
	_, err = verifier.SignCollab(context.Background(), app.CollabClaims{Document: uuid.New(), Requester: uuid.New(), Effective: uuid.New(), Role: "view"}, time.Now())
	require.ErrorIs(t, err, app.ErrInvalidCollabToken)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = signer.SignCollab(ctx, app.CollabClaims{}, time.Now())
	require.ErrorIs(t, err, context.Canceled)
	_, err = verifier.VerifyCollab(ctx, "ignored", time.Now())
	require.ErrorIs(t, err, context.Canceled)
}
