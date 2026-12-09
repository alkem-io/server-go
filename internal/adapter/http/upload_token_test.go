package http

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// The only core/file upload credential wire.
func TestUploadWireReplayExpiryAndDedicatedKeys(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := NewUploadTokenSigner("uploads", private)
	require.NoError(t, err)
	verifier, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"uploads": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	claims := app.UploadClaims{FileID: uuid.New(), Bucket: uuid.New(), Owner: uuid.New(), Requester: uuid.New(), Effective: uuid.New(), Attributed: uuid.New(), Action: app.UploadCreateAndAttach, Destination: &app.UploadDestination{Slot: "attachment"}, MaxSize: 1024, AllowedMIME: []string{"image/png"}}
	encoded, err := signer.SignUpload(context.Background(), claims, now)
	require.NoError(t, err)
	repeated, err := signer.SignUpload(context.Background(), claims, now)
	require.NoError(t, err)
	require.Equal(t, encoded, repeated, "signing must carry the caller's intent unchanged")
	claims.ExpiresAt = now.Unix() + 300
	for range 2 {
		actual, verifyErr := verifier.VerifyUpload(context.Background(), encoded, now.Add(299*time.Second))
		require.NoError(t, verifyErr)
		require.Equal(t, claims, actual)
	}
	_, err = verifier.VerifyUpload(context.Background(), encoded, now.Add(300*time.Second))
	require.ErrorIs(t, err, app.ErrInvalidUploadToken)
	other, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	wrongKey, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"uploads": other})
	require.NoError(t, err)
	_, err = wrongKey.VerifyUpload(context.Background(), encoded, now)
	require.ErrorIs(t, err, app.ErrInvalidUploadToken)
}

func TestUploadWireRejectsInvalidSignedClaimsAndHeaders(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	verifier, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"uploads": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	owner := uuid.New()
	base := jwt.MapClaims{"file_id": uuid.New(), "bucket": uuid.New(), "owner": owner, "requester": uuid.New(), "effective": uuid.New(), "attributed": uuid.New(), "action": app.UploadCreateAndAttach, "destination": app.UploadDestination{Slot: "attachment"}, "max_size": int64(0), "allowed_mime": []string{"image/png"}, "exp": now.Unix() + 300}
	sign := func(claims jwt.MapClaims, mutate func(map[string]any)) string {
		t.Helper()
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		token.Header["typ"], token.Header["kid"] = uploadJWSMediaType, "uploads"
		if mutate != nil {
			mutate(token.Header)
		}
		encoded, signErr := token.SignedString(private)
		require.NoError(t, signErr)
		return encoded
	}
	for _, key := range []string{"file_id", "bucket", "owner", "requester", "effective", "attributed", "action", "destination", "max_size", "allowed_mime", "exp"} {
		t.Run("missing_"+key, func(t *testing.T) {
			claimsCopy := cloneUploadClaims(base)
			delete(claimsCopy, key)
			_, verifyErr := verifier.VerifyUpload(context.Background(), sign(claimsCopy, nil), now)
			require.ErrorIs(t, verifyErr, app.ErrInvalidUploadToken)
		})
	}
	for _, bad := range []struct {
		key   string
		value any
	}{
		{"purpose", nil}, {"purpose", "unknown-purpose"}, {"file_id", nil}, {"file_id", uuid.Nil.String()}, {"file_id", "bad-uuid"}, {"file_id", 17}, {"unknown", true}, {"max_size", -1}, {"max_size", 1.5}, {"max_size", "1"}, {"max_size", nil},
		{"action", "UNKNOWN"}, {"action", app.UploadReplaceContent}, {"action", app.UploadStageMedia}, {"action", nil},
		{"destination", nil}, {"destination", map[string]any{"slot": "attachment", "unexpected": true}}, {"destination", map[string]any{"slot": ""}},
		{"max_size", json.Number("9223372036854775808")}, {"exp", 1800000300.5}, {"exp", nil},
		{"allowed_mime", []string{}}, {"allowed_mime", []string{""}}, {"allowed_mime", "image/png"},
		{"bucket", "not-a-uuid"}, {"bucket", uuid.Nil}, {"owner", nil}, {"owner", uuid.Nil}, {"requester", 17}, {"effective", "junk"}, {"attributed", uuid.Nil}, {"attributed", nil}, {"role", "attachment"}, {"jti", uuid.New()},
	} {
		claimsCopy := cloneUploadClaims(base)
		claimsCopy[bad.key] = bad.value
		_, verifyErr := verifier.VerifyUpload(context.Background(), sign(claimsCopy, nil), now)
		require.ErrorIs(t, verifyErr, app.ErrInvalidUploadToken, "%s=%v", bad.key, bad.value)
	}
	for _, mutate := range []func(map[string]any){
		func(h map[string]any) { h["extra"] = true },
		func(h map[string]any) { delete(h, "kid") },
		func(h map[string]any) { h["kid"] = "login" },
		func(h map[string]any) { h["typ"] = "JWT" },
		func(h map[string]any) { h["typ"] = nil },
	} {
		_, verifyErr := verifier.VerifyUpload(context.Background(), sign(base, mutate), now)
		require.ErrorIs(t, verifyErr, app.ErrInvalidUploadToken)
	}
	for _, malformed := range []string{"", "a.b.c", sign(base, nil) + "=", sign(base, nil) + "x"} {
		_, verifyErr := verifier.VerifyUpload(context.Background(), malformed, now)
		require.ErrorIs(t, verifyErr, app.ErrInvalidUploadToken)
	}
}

func cloneUploadClaims(source jwt.MapClaims) jwt.MapClaims {
	claimsCopy := make(jwt.MapClaims, len(source))
	for key, value := range source {
		claimsCopy[key] = value
	}
	return claimsCopy
}

func TestUploadWireRejectsMisconfiguredKeysAndCancelledRequests(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	for _, key := range []ed25519.PrivateKey{nil, private[:31]} {
		_, err = NewUploadTokenSigner("upload", key)
		require.ErrorIs(t, err, app.ErrInvalidUploadToken)
	}
	_, err = NewUploadTokenSigner("", private)
	require.ErrorIs(t, err, app.ErrInvalidUploadToken)
	for _, keys := range []map[string]ed25519.PublicKey{nil, {"": public}, {"upload": public[:31]}} {
		_, err = NewUploadTokenVerifier(keys)
		require.ErrorIs(t, err, app.ErrInvalidUploadToken)
	}
	verifier, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"upload": public})
	require.NoError(t, err)
	_, err = verifier.SignUpload(context.Background(), app.UploadClaims{}, time.Now())
	require.ErrorIs(t, err, app.ErrInvalidUploadToken)
	signer, err := NewUploadTokenSigner("upload", private)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = signer.SignUpload(ctx, app.UploadClaims{}, time.Now())
	require.ErrorIs(t, err, context.Canceled)
	_, err = verifier.VerifyUpload(ctx, "ignored", time.Now())
	require.ErrorIs(t, err, context.Canceled)
}

func TestFileCredentialsRejectAmbiguousSignedObjects(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	upload, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"test": public})
	require.NoError(t, err)
	wopi, err := NewWOPITokenVerifier(map[string]ed25519.PublicKey{"test": public})
	require.NoError(t, err)
	collab, err := NewCollabTokenVerifier(map[string]ed25519.PublicKey{"test": public})
	require.NoError(t, err)
	now := time.Unix(1800000000, 0)
	for _, protocol := range []struct {
		mediaType, body string
		verify          func(string) error
	}{
		{uploadJWSMediaType, `{"file_id":"00000000-0000-0000-0000-000000000004","bucket":"00000000-0000-0000-0000-000000000001","owner":"00000000-0000-0000-0000-000000000002","action":"CREATE_AND_ATTACH","destination":{"slot":"attachment","display_name":""},"requester":"00000000-0000-0000-0000-000000000003","effective":"00000000-0000-0000-0000-000000000005","attributed":"00000000-0000-0000-0000-000000000005","max_size":1024,"allowed_mime":["text/plain"],"exp":1800000300}`, func(encoded string) error {
			_, err := upload.VerifyUpload(context.Background(), encoded, now)
			return err
		}},
		{collabJWSMediaType, `{"document":"00000000-0000-0000-0000-000000000002","requester":"00000000-0000-0000-0000-000000000001","effective":"00000000-0000-0000-0000-000000000003","role":"view","operation":"READ","operation_resource":"00000000-0000-0000-0000-000000000002","room":{"mode":"multi"},"exp":1800000300}`, func(encoded string) error {
			_, err := collab.VerifyCollab(context.Background(), encoded, now)
			return err
		}},
		{wopiJWSMediaType, `{"requester":"00000000-0000-0000-0000-000000000001","effective":"00000000-0000-0000-0000-000000000003","document":"00000000-0000-0000-0000-000000000002","operation":"READ","operation_resource":"00000000-0000-0000-0000-000000000002","exp":1800000300}`, func(encoded string) error { _, err := wopi.VerifyWOPI(context.Background(), encoded, now); return err }},
	} {
		header := `{"alg":"EdDSA","typ":"` + protocol.mediaType + `","kid":"test"}`
		require.NoError(t, protocol.verify(signFileObject(t, private, header, protocol.body)))
		for _, key := range []string{"requester", "effective"} {
			for _, invalid := range []string{`null`, `"00000000-0000-0000-0000-000000000000"`, `"not-a-uuid"`, `17`} {
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(protocol.body), &fields))
				fields[key] = json.RawMessage(invalid)
				raw, err := json.Marshal(fields)
				require.NoError(t, err)
				require.Error(t, protocol.verify(signFileObject(t, private, header, string(raw))), "%s: %s=%s", protocol.mediaType, key, invalid)
			}
		}
		for _, legacy := range []string{"actor", "actor_id", "created_by"} {
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(protocol.body), &fields))
			fields[legacy] = fields["effective"]
			delete(fields, "requester")
			delete(fields, "effective")
			raw, err := json.Marshal(fields)
			require.NoError(t, err)
			require.Error(t, protocol.verify(signFileObject(t, private, header, string(raw))), "%s refuses legacy %s", protocol.mediaType, legacy)
		}
		for _, object := range []struct {
			body bool
			raw  string
		}{{true, protocol.body}, {false, header}} {
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(object.raw), &fields))
			for key, value := range fields {
				for _, changed := range []string{key, strings.ToUpper(key)} {
					ambiguous := fmt.Sprintf("%s,%q:%s}", object.raw[:len(object.raw)-1], changed, value)
					badHeader, badBody := header, protocol.body
					if object.body {
						badBody = ambiguous
					} else {
						badHeader = ambiguous
					}
					require.Error(t, protocol.verify(signFileObject(t, private, badHeader, badBody)), "%s: %s", protocol.mediaType, ambiguous)
				}
			}
		}
	}
}

func signFileObject(t *testing.T, private ed25519.PrivateKey, header, payload string) string {
	t.Helper()
	body := base64.RawURLEncoding.EncodeToString([]byte(header)) + "." + base64.RawURLEncoding.EncodeToString([]byte(payload))
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(private, []byte(body)))
}

func TestMatrixUploadPurposeIsSignedAndCannotBeReinterpreted(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := NewUploadTokenSigner("matrix-upload", private)
	require.NoError(t, err)
	verifier, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"matrix-upload": public})
	require.NoError(t, err)
	actor := uuid.New()
	claims := app.UploadClaims{FileID: uuid.New(), Bucket: actor, Owner: actor, Requester: actor, Effective: actor, Attributed: actor, Action: app.UploadStageMedia, MaxSize: 4096, AllowedMIME: []string{"application/pdf"}, Purpose: app.MatrixUploadPurpose}
	token, err := signer.SignUpload(t.Context(), claims, time.Now())
	require.NoError(t, err)
	actual, err := verifier.VerifyUpload(t.Context(), token, time.Now())
	require.NoError(t, err)
	require.Equal(t, app.MatrixUploadPurpose, actual.Purpose)
	claims.Purpose = "unknown-purpose"
	token, err = signer.SignUpload(t.Context(), claims, time.Now())
	require.NoError(t, err)
	_, err = verifier.VerifyUpload(t.Context(), token, time.Now())
	require.ErrorIs(t, err, app.ErrInvalidUploadToken)
}
