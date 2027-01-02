package middleware

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

const testIssuer = "https://hydra.test/"

func verifiedActor(ctx context.Context, _, _ uuid.UUID) (app.ActorContext, error) {
	return app.ActorFrom(ctx), nil
}

func TestRemoteBearerKeepsConcurrentProviderFailuresDistinctFromTokenRefusals(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	wrong, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/malformed":
			_, _ = w.Write([]byte("not JSON"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"}}})
		}
	}))
	t.Cleanup(server.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	remote := NewHydraBearer(testIssuer, oidc.NewRemoteKeySet(t.Context(), server.URL), []string{"alkemio-web"})
	valid := mintBearer(t, key, nil)
	_, err = remote.Verify(t.Context(), valid)
	require.NoError(t, err, "prime the original shared RemoteKeySet cache")
	var pending sync.WaitGroup
	for _, tc := range []struct {
		name   string
		bearer *HydraBearer
		token  string
		status int
	}{
		{"cached valid", remote, valid, http.StatusOK},
		{"wrong signature", remote, mintBearer(t, wrong, nil), http.StatusUnauthorized},
		{"expired", remote, mintBearer(t, key, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), http.StatusUnauthorized},
		{"provider503", NewHydraBearer(testIssuer, oidc.NewRemoteKeySet(t.Context(), server.URL+"/unavailable"), []string{"alkemio-web"}), valid, http.StatusServiceUnavailable},
		{"provider decode", NewHydraBearer(testIssuer, oidc.NewRemoteKeySet(t.Context(), server.URL+"/malformed"), []string{"alkemio-web"}), valid, http.StatusServiceUnavailable},
		{"provider network", NewHydraBearer(testIssuer, oidc.NewRemoteKeySet(t.Context(), closed.URL), []string{"alkemio-web"}), valid, http.StatusServiceUnavailable},
	} {
		for range 8 {
			pending.Go(func() {
				request := httptest.NewRequest(http.MethodGet, "/api/private/graphql", nil)
				request.Header.Set("Authorization", "Bearer "+tc.token)
				response := httptest.NewRecorder()
				called := false
				handler := Auth(AuthConfig{Bearer: tc.bearer, Resolve: verifiedActor}, zap.NewNop(),
					http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
				handler.ServeHTTP(response, request)
				if response.Code != tc.status || called != (tc.status == http.StatusOK) {
					t.Errorf("%s: status=%d, handler=%v, body=%s", tc.name, response.Code, called, response.Body.String())
				}
				if tc.status == http.StatusServiceUnavailable && response.Header().Get("Retry-After") != "5" {
					t.Errorf("%s: missing retry response", tc.name)
				}
			})
		}
	}
	pending.Wait()
}

func TestBearerSessionInformationUsesVerifiedClaims(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	bearer := NewHydraBearer(testIssuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, []string{"alkemio-web"})
	issued := time.Now().Add(-time.Minute).Unix()
	for _, verified := range []bool{false, true} {
		var got app.ActorContext
		handler := Auth(AuthConfig{Bearer: bearer, Resolve: verifiedActor}, zap.NewNop(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = app.ActorFrom(r.Context()) }))
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("Authorization", "Bearer "+mintBearer(t, key, func(c jwt.MapClaims) {
			c["iat"], c["email"], c["email_verified"] = issued, "Identity@EXAMPLE.test", verified
			if verified {
				c["ext"] = map[string]string{"acr": "aal2"}
			}
		}))
		handler.ServeHTTP(httptest.NewRecorder(), request)
		require.True(t, got.Authentication.Authenticated)
		require.False(t, got.Authentication.Fresh)
		require.Equal(t, issued, got.Authentication.IssuedAt.Unix())
		require.Equal(t, []string{"bearer"}, got.Authentication.AuthMethods)
		require.Equal(t, verified, got.Authentication.AAL2)
		require.Nil(t, got.Authentication.SecondFactorWays)
		if verified {
			require.Equal(t, "identity@example.test", got.VerifiedEmail)
		} else {
			require.Empty(t, got.VerifiedEmail)
		}
	}
	_, err = bearer.Verify(context.Background(), mintBearer(t, key, func(c jwt.MapClaims) { c["email_verified"] = "true" }))
	require.Error(t, err)
}

// A device-bound grant's token names its device by the Matrix device scope and its family by the consent request id
// (#270); a token without a family is not device-bound, and two device scopes name no device.
func TestBearerCarriesTheMatrixDeviceOfADeviceBoundGrant(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	bearer := NewHydraBearer(testIssuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, []string{"alkemio-web"})
	family := uuid.New()
	for name, tc := range map[string]struct {
		scopes []string
		family any
		want   *app.MatrixDevice
	}{
		"device-bound":      {[]string{"urn:matrix:client:api:*", "urn:matrix:client:device:PHONE"}, family, &app.MatrixDevice{ID: "PHONE", Family: family}},
		"two device scopes": {[]string{"urn:matrix:client:device:PHONE", "urn:matrix:client:device:TABLET"}, family, &app.MatrixDevice{Family: family}},
		"no family":         {[]string{"urn:matrix:client:device:PHONE"}, nil, nil},
	} {
		var got app.ActorContext
		handler := Auth(AuthConfig{Bearer: bearer, Resolve: verifiedActor}, zap.NewNop(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = app.ActorFrom(r.Context()) }))
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("Authorization", "Bearer "+mintBearer(t, key, func(c jwt.MapClaims) {
			c["scp"] = tc.scopes
			if tc.family != nil {
				c["ext"] = map[string]any{"consent_request_id": tc.family}
			}
		}))
		handler.ServeHTTP(httptest.NewRecorder(), request)
		require.True(t, got.Authentication.Authenticated, name)
		require.Equal(t, tc.want, got.Authentication.Device, name)
	}
}

func mintBearer(t *testing.T, key *rsa.PrivateKey, mutate func(jwt.MapClaims)) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": testIssuer, "aud": "alkemio-web", "sub": uuid.NewString(),
		"iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix(),
		"alkemio_actor_id": uuid.NewString(),
	}
	if mutate != nil {
		mutate(claims)
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Invalid external bearer claims never establish an actor.
func TestHydraBearerMatrix(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	bearer := NewHydraBearer(testIssuer,
		&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}},
		[]string{"alkemio-web", "synapse-client"})

	cases := []struct {
		name   string
		token  string
		wantOK bool
	}{
		{"valid allow-listed aud", mintBearer(t, key, nil), true},
		{"second allow-listed aud", mintBearer(t, key, func(c jwt.MapClaims) { c["aud"] = "synapse-client" }), true},
		{"wrong aud", mintBearer(t, key, func(c jwt.MapClaims) { c["aud"] = "evil-client" }), false},
		{"expired", mintBearer(t, key, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), false},
		{"missing actor claim", mintBearer(t, key, func(c jwt.MapClaims) { delete(c, "alkemio_actor_id") }), false},
		{"malformed actor claim", mintBearer(t, key, func(c jwt.MapClaims) { c["alkemio_actor_id"] = "not-a-uuid" }), false},
		{"wrong issuer", mintBearer(t, key, func(c jwt.MapClaims) { c["iss"] = "https://evil.test/" }), false},
		{"bad signature", mintBearer(t, wrongKey, nil), false},
		{"garbage", "not.a.jwt", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			identity, err := bearer.Verify(context.Background(), tc.token)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				if identity.ActorID == uuid.Nil || identity.KratosID == uuid.Nil {
					t.Fatalf("ids not extracted: actor=%s kratos=%s", identity.ActorID, identity.KratosID)
				}
				return
			}
			if err == nil {
				t.Fatal("want rejection, token accepted")
			}
		})
	}
}

func TestAuthChainRejectsAnInvalidBearer(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	bearer := NewHydraBearer(testIssuer,
		&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, []string{"alkemio-web"})

	var got app.ActorContext
	h := Auth(AuthConfig{Bearer: bearer, Dev: config.NonInteractive{}, Resolve: verifiedActor}, zap.NewNop(),
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = app.ActorFrom(r.Context())
		}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mintBearer(t, key, nil))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got.Anonymous || got.Effective == uuid.Nil || got.KratosID == uuid.Nil {
		t.Fatalf("valid bearer must authenticate with kratos id: %+v", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+mintBearer(t, key, func(c jwt.MapClaims) { c["aud"] = "evil" }))
	got = app.ActorContext{}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, app.ActorContext{}, got, "invalid credentials must not reach the handler")
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"UNAUTHENTICATED"`)
}
