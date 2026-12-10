package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/session"
)

func TestSessionInformationComesFromSessionIssuance(t *testing.T) {
	for _, verified := range []bool{false, true} {
		t.Run(map[bool]string{false: "unverified", true: "verified"}[verified], func(t *testing.T) {
			h := newBFFHarness(t)
			authenticatedAt := time.Now().Add(-time.Minute).Unix()
			h.op.authClaims = jwt.MapClaims{"auth_time": authenticatedAt, "amr": []string{"pwd", "mfa"}, "email": "Identity@EXAMPLE.test", "email_verified": verified}
			h.sc.PrivilegedSessionMaxAge = 15 * time.Minute
			h.srv.Config.Handler.(chi.Router).Handle("/session-info", middleware.Auth(middleware.AuthConfig{Session: h.sc, Resolve: sessionFixtureActor}, zap.NewNop(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewEncoder(w).Encode(app.ActorFrom(r.Context())))
			})))
			login := h.login("/")
			require.Equal(t, http.StatusFound, login.status)
			read := func() app.ActorContext {
				t.Helper()
				response := h.get("/session-info")
				require.Equal(t, http.StatusOK, response.status)
				var actor app.ActorContext
				require.NoError(t, json.Unmarshal([]byte(response.body), &actor))
				return actor
			}
			actor := read()
			require.True(t, actor.Authentication.Authenticated)
			require.True(t, actor.Authentication.Fresh)
			h.store.mu.Lock()
			var createdAt int64
			for _, record := range h.store.m {
				createdAt = record.CreatedAt
			}
			h.store.mu.Unlock()
			require.Greater(t, createdAt, authenticatedAt)
			require.Equal(t, createdAt, actor.Authentication.IssuedAt.Unix())
			require.Equal(t, []string{"pwd", "mfa"}, actor.Authentication.AuthMethods)
			if verified {
				require.Equal(t, "identity@example.test", actor.VerifiedEmail)
			} else {
				require.Empty(t, actor.VerifiedEmail)
			}
			require.Equal(t, http.StatusNoContent, h.get("/api/auth/oidc/refresh").status)
			refreshed := read()
			require.Equal(t, actor.Authentication, refreshed.Authentication, "token refresh must not make authentication newer")
			h.store.mu.Lock()
			for _, record := range h.store.m {
				record.CreatedAt = time.Now().Add(-16 * time.Minute).Unix()
				record.LastExtendedAt = time.Now().Unix()
			}
			h.store.mu.Unlock()
			require.False(t, read().Authentication.Fresh, "idle extension must not grant fresh authentication")
		})
	}
}

func TestSessionInformationAnonymousAndGuest(t *testing.T) {
	h := newBFFHarness(t)
	h.srv.Config.Handler.(chi.Router).Handle("/session-info", middleware.Auth(middleware.AuthConfig{Session: h.sc, Resolve: sessionFixtureActor}, zap.NewNop(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(app.ActorFrom(r.Context())))
	})))
	// No cookie is always an anonymous HTTP request.
	response, err := http.Get(h.srv.URL + "/session-info")
	require.NoError(t, err)
	var actor app.ActorContext
	require.NoError(t, json.NewDecoder(response.Body).Decode(&actor))
	require.NoError(t, response.Body.Close())
	require.True(t, actor.Anonymous)
	guest := uuid.New()
	now := time.Now().Unix()
	sid, err := h.store.Create(context.Background(), &session.Session{ActorID: guest, AMR: []string{"guest"}, CreatedAt: now, AbsoluteExpiresAt: now + 3600, ExpiresAt: now + 1800})
	require.NoError(t, err)
	request, err := http.NewRequest(http.MethodGet, h.srv.URL+"/session-info", nil)
	require.NoError(t, err)
	request.AddCookie(&http.Cookie{Name: h.sc.CookieName, Value: middleware.SignSession(sid, h.sc.Key), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(response.Body).Decode(&actor))
	require.NoError(t, response.Body.Close())
	require.Equal(t, guest, actor.Effective)
	require.False(t, actor.Anonymous)
	require.True(t, actor.Authentication.Authenticated)
	require.False(t, actor.Authentication.Fresh)
	require.Nil(t, actor.Authentication.IssuedAt)
	require.Equal(t, []string{"guest"}, actor.Authentication.AuthMethods)
}

func TestRefreshUsesLatestValidatedEmailWithoutReauthentication(t *testing.T) {
	h := newBFFHarness(t)
	authenticatedAt := time.Now().Add(-time.Minute).Unix()
	h.op.authClaims = jwt.MapClaims{"email": "old@example.test", "email_verified": true, "auth_time": authenticatedAt, "amr": []string{"pwd"}}
	require.Equal(t, http.StatusFound, h.login("/").status)
	for _, next := range []jwt.MapClaims{
		{"email": "NEW@EXAMPLE.test", "email_verified": true},
		{"email": "new@example.test", "email_verified": false},
		{"email": "restored@example.test", "email_verified": true},
		{},
	} {
		h.op.mu.Lock()
		next["auth_time"] = time.Now().Unix()
		next["amr"] = []string{"mfa"}
		h.op.authClaims = next
		h.op.mu.Unlock()
		h.store.mu.Lock()
		for _, record := range h.store.m {
			record.LastRefreshedAt = 0
		}
		h.store.mu.Unlock()
		require.Equal(t, http.StatusNoContent, h.get("/api/auth/oidc/refresh").status)
		h.store.mu.Lock()
		records := make([]session.Session, 0, len(h.store.m))
		for _, record := range h.store.m {
			records = append(records, *record)
		}
		h.store.mu.Unlock()
		require.Len(t, records, 1)
		expected := ""
		if verified, _ := next["email_verified"].(bool); verified {
			expected = strings.ToLower(next["email"].(string))
		}
		require.Equal(t, expected, records[0].VerifiedEmail)
		require.Greater(t, records[0].CreatedAt, authenticatedAt)
		require.Equal(t, []string{"pwd"}, records[0].AMR)
	}
}

func TestRefreshRejectsInvalidIdentityBeforeUpdatingSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims jwt.MapClaims
	}{
		{"subject", jwt.MapClaims{"sub": uuid.NewString()}},
		{"issuer", jwt.MapClaims{"iss": "https://other.example.test"}},
		{"audience", jwt.MapClaims{"aud": "other-client"}},
		{"expired", jwt.MapClaims{"exp": time.Now().Add(-time.Hour).Unix()}},
		{"malformed claims", jwt.MapClaims{"email_verified": "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBFFHarness(t)
			h.op.authClaims = jwt.MapClaims{"email": "old@example.test", "email_verified": true}
			require.Equal(t, http.StatusFound, h.login("/").status)
			h.op.mu.Lock()
			h.op.authClaims = tc.claims
			h.op.mu.Unlock()
			response := h.get("/api/auth/oidc/refresh")
			require.Equal(t, http.StatusUnauthorized, response.status)
			h.store.mu.Lock()
			remaining := len(h.store.m)
			h.store.mu.Unlock()
			require.Zero(t, remaining)
			require.Equal(t, http.StatusUnauthorized, h.get("/api/auth/oidc/id-token-hint").status)
		})
	}
}

func TestRefreshWithoutIDTokenWithdrawsEmailAuthorityOnly(t *testing.T) {
	h := newBFFHarness(t)
	authenticatedAt := time.Now().Add(-time.Minute).Unix()
	h.op.authClaims = jwt.MapClaims{"email": "old@example.test", "email_verified": true, "auth_time": authenticatedAt, "amr": []string{"pwd"}}
	require.Equal(t, http.StatusFound, h.login("/").status)
	h.store.mu.Lock()
	var before session.Session
	for _, record := range h.store.m {
		before = *record
	}
	h.store.mu.Unlock()
	h.op.mu.Lock()
	h.op.omitIDToken = true
	h.op.mu.Unlock()
	require.Equal(t, http.StatusNoContent, h.get("/api/auth/oidc/refresh").status)
	h.store.mu.Lock()
	records := make([]session.Session, 0, len(h.store.m))
	for _, record := range h.store.m {
		records = append(records, *record)
	}
	h.store.mu.Unlock()
	require.Len(t, records, 1)
	after := records[0]
	require.Empty(t, after.VerifiedEmail)
	require.Equal(t, before.IDToken, after.IDToken)
	require.Equal(t, before.CreatedAt, after.CreatedAt)
	require.Equal(t, before.AMR, after.AMR)
	require.NotEqual(t, before.AccessToken, after.AccessToken)
	require.NotEqual(t, before.RefreshToken, after.RefreshToken)
	require.Equal(t, http.StatusOK, h.get("/api/auth/oidc/id-token-hint").status)
}

func TestCallbackRejectsMissingIdentityTokenAndWrongNonce(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "wrong nonce", true: "missing token"}[missing], func(t *testing.T) {
			h := newBFFHarness(t)
			login := h.get("/api/auth/oidc/login?returnTo=%2F")
			require.Equal(t, http.StatusFound, login.status)
			location, err := url.Parse(login.header.Get("Location"))
			require.NoError(t, err)
			h.op.mu.Lock()
			h.op.omitIDToken = missing
			h.op.mu.Unlock()
			code := uuid.NewString()
			if missing {
				code = location.Query().Get("nonce")
			}
			response := h.get("/api/auth/oidc/callback?state=" + url.QueryEscape(location.Query().Get("state")) + "&code=" + url.QueryEscape(code))
			require.Equal(t, http.StatusFound, response.status)
			require.Equal(t, "/login?app_signin=failed", response.header.Get("Location"))
			h.store.mu.Lock()
			count := len(h.store.m)
			h.store.mu.Unlock()
			require.Zero(t, count, "unverified identity cannot create a session")
		})
	}
}
