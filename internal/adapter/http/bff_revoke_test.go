package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/config"
)

func (op *stubOP) lastMintedRefreshToken() string {
	op.mu.Lock()
	defer op.mu.Unlock()
	for i := len(op.minted) - 1; i >= 0; i-- {
		if strings.HasPrefix(op.minted[i], "stub-refresh-token-") {
			return op.minted[i]
		}
	}
	return ""
}

func (op *stubOP) revocations() []map[string]string {
	op.mu.Lock()
	defer op.mu.Unlock()
	out := make([]map[string]string, 0, len(op.revoked))
	for _, form := range op.revoked {
		out = append(out, map[string]string{"token": form.Get("token"), "token_type_hint": form.Get("token_type_hint"), "client_id": form.Get("client_id")})
	}
	return out
}

func (h *bffHarness) destroyDuringNextUpdate() {
	h.store.beforeUpdate = func(sid string) { _ = h.store.Destroy(context.Background(), sid, "logout") }
}

// A logout that lands while a refresh rotates the token set leaves the new refresh token with no session to hold it. It is
// revoked at the issuer, so no live grant outlives the logout, and the answer stays the 401 of a destroyed session.
func TestMidRotationLogoutRevokesTheRotatedGrant(t *testing.T) {
	h := newBFFHarness(t)
	h.login("/")
	h.destroyDuringNextUpdate()

	res := h.get("/api/auth/oidc/refresh")
	require.Equal(t, http.StatusUnauthorized, res.status)
	require.Contains(t, res.body, "session_terminated")
	require.Equal(t, []map[string]string{{
		"token": h.op.lastMintedRefreshToken(), "token_type_hint": "refresh_token", "client_id": "alkemio-web-go",
	}}, h.op.revocations(), "exactly the rotated refresh token is revoked")
}

// The revoke must not inherit a request cancellation that arrives after the
// token rotation but before the destroyed-session Update reports its tombstone.
func TestMidRotationLogoutRevokesWithAnAlreadyCancelledRequestContext(t *testing.T) {
	h := newBFFHarness(t)
	h.login("/")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.store.beforeUpdate = func(sid string) {
		cancel()
		_ = h.store.Destroy(context.Background(), sid, "logout")
	}

	res := h.getWithContext(ctx, "/api/auth/oidc/refresh")
	require.Equal(t, http.StatusUnauthorized, res.status)
	require.Equal(t, []map[string]string{{
		"token": h.op.lastMintedRefreshToken(), "token_type_hint": "refresh_token", "client_id": "alkemio-web-go",
	}}, h.op.revocations(), "the revoke outlives the cancelled request")
}

// Revocation is best effort: its failure is logged with the subject and never changes the 401.
func TestRevocationFailureIsOnlyLogged(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	h := newBFFHarnessLogging(t, zap.New(core))
	h.login("/")
	h.op.mu.Lock()
	h.op.revokeStatus = http.StatusInternalServerError
	h.op.mu.Unlock()
	h.destroyDuringNextUpdate()

	res := h.get("/api/auth/oidc/refresh")
	require.Equal(t, http.StatusUnauthorized, res.status)
	require.Contains(t, res.body, "session_terminated")
	require.Len(t, h.op.revocations(), 1)
	entries := logs.FilterMessage("revoking the grant of a session destroyed during refresh failed").All()
	require.Len(t, entries, 1)
	require.Contains(t, entries[0].ContextMap(), "sub")
	require.Contains(t, entries[0].ContextMap()["error"], "issuer answered 500")
}

// A store outage during the rotation is not a logout: the session may still exist, so nothing is revoked and the answer
// stays the 503 of an outage.
func TestStoreOutageDuringRotationRevokesNothing(t *testing.T) {
	h := newBFFHarness(t)
	h.login("/")
	h.store.failUpdate = errors.New("store unreachable")

	res := h.get("/api/auth/oidc/refresh")
	require.Equal(t, http.StatusServiceUnavailable, res.status)
	require.Equal(t, "5", res.header.Get("Retry-After"))
	require.Empty(t, res.header.Values("Set-Cookie"))
	require.Empty(t, h.op.revocations())
}

func TestTemporaryRefreshFailureKeepsTheSession(t *testing.T) {
	h := newBFFHarness(t)
	require.Equal(t, http.StatusFound, h.login("/").status)
	for _, failure := range []string{"temporarily_unavailable", "temporarily_unavailable", "temporarily_unavailable", "invalid_client"} {
		h.op.mu.Lock()
		h.op.refreshFail = failure
		h.op.mu.Unlock()
		res := h.get("/api/auth/oidc/refresh")
		require.Equal(t, http.StatusServiceUnavailable, res.status)
		require.Equal(t, "5", res.header.Get("Retry-After"))
		require.Empty(t, res.header.Values("Set-Cookie"))
	}
	require.Equal(t, http.StatusOK, h.get("/api/auth/oidc/id-token-hint").status)
	h.op.mu.Lock()
	h.op.refreshFail = ""
	h.op.mu.Unlock()
	require.Equal(t, http.StatusNoContent, h.get("/api/auth/oidc/refresh").status)
}

func TestLogoutDuringUnavailableIssuerStaysUnauthenticated(t *testing.T) {
	h := newBFFHarness(t)
	require.Equal(t, http.StatusFound, h.login("/").status)

	started, release := make(chan struct{}, 1), make(chan struct{})
	h.op.mu.Lock()
	h.op.stallEndpoint = "refresh"
	h.op.stallStarted, h.op.stallRelease = started, release
	h.op.mu.Unlock()
	results := make(chan httpResult, 1)
	go func() { results <- h.get("/api/auth/oidc/refresh") }()
	t.Cleanup(func() { close(release) })
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("refresh request never reached the issuer")
	}

	h.store.mu.Lock()
	var sid string
	for id := range h.store.m {
		sid = id
	}
	h.store.mu.Unlock()
	require.NotEmpty(t, sid)
	require.NoError(t, h.store.Destroy(t.Context(), sid, "logout"))
	// Releasing the stalled endpoint produces an unsuccessful token response.
	select {
	case release <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("issuer did not wait for its release")
	}
	select {
	case res := <-results:
		require.Equal(t, http.StatusUnauthorized, res.status)
		require.Contains(t, res.body, "session_terminated")
		require.Contains(t, res.header.Get("Set-Cookie"), "Max-Age=0")
	case <-time.After(time.Second):
		t.Fatal("refresh request did not return after the issuer response")
	}
	require.Empty(t, h.op.revocations())
}

// The BFF cannot honour a logout without the issuer's revocation endpoint, so a discovery document without one is a
// start-up error, like a missing end_session_endpoint.
func TestOIDCClientRequiresTheIssuersRevocationEndpoint(t *testing.T) {
	op := newStubOP(t)
	op.mu.Lock()
	op.noRevocation = true
	op.mu.Unlock()
	_, err := newOIDCClient(context.Background(), config.OIDC{IssuerURL: op.srv.URL, ClientID: "alkemio-web-go", RedirectURI: "http://localhost:3000/api/auth/oidc/callback", HTTPTimeout: time.Second})
	require.ErrorContains(t, err, "no revocation_endpoint")
}

// A revocation that cannot be sent, or is not answered, is an error for the caller to log.
func TestRevocationRequestFailuresAreErrors(t *testing.T) {
	for name, endpoint := range map[string]string{
		"an endpoint that is not a URL":  "http://[::1",
		"an endpoint nothing listens on": "http://127.0.0.1:1/revoke",
	} {
		t.Run(name, func(t *testing.T) {
			c := &oidcClient{revocation: endpoint, httpClient: &http.Client{Timeout: time.Second}}
			require.ErrorContains(t, c.revokeRefreshToken(context.Background(), "token"), "revocation")
		})
	}
}

// A stalled issuer is bounded by the configured OIDC client and follows the
// existing transient refresh failure path rather than leaving the BFF hung.
func TestRefreshTokenCallTimesOutAsServiceUnavailable(t *testing.T) {
	h := newBFFHarnessWithOIDCTimeout(t, zap.NewNop(), 25*time.Millisecond)
	h.login("/")
	h.op.mu.Lock()
	h.op.stallEndpoint = "refresh"
	h.op.stallStarted = make(chan struct{}, 1)
	h.op.stallRelease = make(chan struct{})
	release := h.op.stallRelease
	h.op.mu.Unlock()
	t.Cleanup(func() { close(release) })
	start := time.Now()
	res := h.get("/api/auth/oidc/refresh")
	require.Equal(t, http.StatusServiceUnavailable, res.status)
	require.Less(t, time.Since(start), time.Second, "the configured timeout must bound a stalled issuer")
	select {
	case <-h.op.stallStarted:
	default:
		t.Fatal("refresh request never reached the issuer")
	}
}

func TestOIDCHTTPClientBoundsEveryIssuerCall(t *testing.T) {
	const timeout = 25 * time.Millisecond
	cases := []struct {
		name     string
		endpoint string
		invoke   func(context.Context, *oidcClient) error
	}{
		{name: "discovery", endpoint: "discovery"},
		{
			name:     "code exchange",
			endpoint: "exchange",
			invoke: func(ctx context.Context, client *oidcClient) error {
				_, _, err := client.exchange(ctx, "code", "verifier", "nonce")
				return err
			},
		},
		{
			name:     "refresh",
			endpoint: "refresh",
			invoke: func(ctx context.Context, client *oidcClient) error {
				_, err := client.refresh(ctx, "refresh-token")
				return err
			},
		},
		{
			name:     "revoke",
			endpoint: "revoke",
			invoke: func(ctx context.Context, client *oidcClient) error {
				return client.revokeRefreshToken(ctx, "refresh-token")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := newStubOP(t)
			op.mu.Lock()
			op.stallEndpoint = tc.endpoint
			op.stallStarted = make(chan struct{}, 1)
			op.stallRelease = make(chan struct{})
			release := op.stallRelease
			op.mu.Unlock()
			t.Cleanup(func() { close(release) })
			cfg := config.OIDC{IssuerURL: op.srv.URL, ClientID: op.clientID, RedirectURI: "http://localhost:3000/api/auth/oidc/callback", HTTPTimeout: timeout}

			started := time.Now()
			if tc.invoke == nil {
				_, err := newOIDCClient(context.Background(), cfg)
				require.Error(t, err)
			} else {
				op.mu.Lock()
				op.stallEndpoint = ""
				op.mu.Unlock()
				client, err := newOIDCClient(context.Background(), cfg)
				require.NoError(t, err)
				op.mu.Lock()
				op.stallEndpoint = tc.endpoint
				op.mu.Unlock()
				require.Error(t, tc.invoke(context.Background(), client))
			}
			require.Less(t, time.Since(started), time.Second, "the OIDC HTTP client must bound %s", tc.endpoint)
			select {
			case <-op.stallStarted:
			default:
				t.Fatalf("%s never reached the issuer", tc.endpoint)
			}
		})
	}
}
