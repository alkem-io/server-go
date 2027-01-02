package http

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
)

func TestNativeHandoffAcrossBrowserAndWebView(t *testing.T) {
	addr := config.IntegrationRedisAddr()
	require.NotEmpty(t, addr, "REDIS_ADDR required")
	client := goredis.NewClient(&goredis.Options{Addr: addr})
	defer func() { require.NoError(t, client.Close()) }()
	op := newStubOP(t)
	op.authClaims = jwt.MapClaims{"acr": "aal2"}
	routes, sc := handoffRoutes(t, op, client, "https://sandbox-alkem.io", "")
	verifier := "app-webview-proof"
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])

	for _, name := range []string{"success and replay", "mismatched verifier burns the code", "missing verifier burns the code", "expired", "concurrent redemption"} {
		t.Run(name, func(t *testing.T) {
			authURL, preAuth := startHandoff(t, routes, challenge, "")
			result := finishHandoff(t, routes, authURL, preAuth)
			target, err := url.Parse(result.Header().Get("Location"))
			require.NoError(t, err)
			require.Equal(t, "io.alkem.app.sandbox", target.Scheme)
			require.Equal(t, "/auth/callback", target.Path)
			code := target.Query().Get("code")
			require.Regexp(t, appChallengePattern, code)
			require.Equal(t, "io.alkem.app.sandbox:/auth/callback?code="+code, result.Header().Get("Location"))
			requireAppBrowserCleared(t, result)
			key := "alkemio:apphandoff:" + code
			t.Cleanup(func() { _ = client.Del(context.WithoutCancel(t.Context()), key).Err() })
			ttl, err := client.TTL(t.Context(), key).Result()
			require.NoError(t, err)
			require.Positive(t, ttl)
			require.LessOrEqual(t, ttl, time.Minute)
			raw, err := client.Get(t.Context(), key).Bytes()
			require.NoError(t, err)
			var issued session.AppHandoff
			require.NoError(t, json.Unmarshal(raw, &issued))
			require.True(t, issued.Bundle.AAL2)
			require.NotNil(t, issued.Bundle.SecondFactorWays)
			require.Zero(t, *issued.Bundle.SecondFactorWays)

			redeem := func(proof string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/app-handoff?code="+code, nil)
				if proof != "" {
					request.Header.Set(appVerifierHeader, proof)
				}
				response := httptest.NewRecorder()
				routes.ServeHTTP(response, request)
				return response
			}
			switch name {
			case "success and replay":
				checkHandoffSession(t, redeem(verifier), sc.Store, sc, issued.Bundle)
				requireFailedHandoff(t, redeem(verifier))
			case "mismatched verifier burns the code":
				requireFailedHandoff(t, redeem("other-app"))
				requireFailedHandoff(t, redeem(verifier))
			case "missing verifier burns the code":
				requireFailedHandoff(t, redeem(""))
				requireFailedHandoff(t, redeem(verifier))
			case "expired":
				require.NoError(t, client.PExpire(t.Context(), key, time.Millisecond).Err())
				require.Eventually(t, func() bool { return client.Exists(t.Context(), key).Val() == 0 }, time.Second, time.Millisecond)
				requireFailedHandoff(t, redeem(verifier))
			case "concurrent redemption":
				replies := make(chan *httptest.ResponseRecorder, 2)
				go func() { replies <- redeem(verifier) }()
				go func() { replies <- redeem(verifier) }()
				first, second := <-replies, <-replies
				if first.Header().Get("Location") != "/spaces" {
					first, second = second, first
				}
				checkHandoffSession(t, first, sc.Store, sc, issued.Bundle)
				requireFailedHandoff(t, second)
			}
		})
	}
	t.Run("provider refusal returns to the app", func(t *testing.T) {
		_, preAuth := startHandoff(t, routes, challenge, "")
		request := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?error=access_denied", nil)
		request.AddCookie(preAuth)
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, request)
		require.Equal(t, http.StatusFound, response.Code)
		require.Equal(t, "io.alkem.app.sandbox:/auth/callback?error=token_exchange_failed", response.Header().Get("Location"))
		requireAppBrowserCleared(t, response)
	})
	startHandoff(t, routes, challenge, "https://example.test/login")
	startHandoff(t, routes, "invalid!", "")
}

func TestCallbackFailureLandsOnTheSignInScreen(t *testing.T) {
	addr := config.IntegrationRedisAddr()
	require.NotEmpty(t, addr, "REDIS_ADDR required")
	client := goredis.NewClient(&goredis.Options{Addr: addr})
	defer func() { require.NoError(t, client.Close()) }()
	routes, sc := handoffRoutes(t, newStubOP(t), client, "https://sandbox-alkem.io", "")
	digest := sha256.Sum256([]byte("app-webview-proof"))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	now := time.Now()
	// The app challenge makes the row tell expiry apart from a later rejection: an accepted cookie would answer
	// with the app scheme, not the web landing.
	expired := &preAuthState{State: "expired-state", AppChallenge: challenge, RegisteredClaims: jwt.RegisteredClaims{
		IssuedAt: jwt.NewNumericDate(now.Add(-31 * time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(-time.Minute)),
	}}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, expired).SignedString(sc.Key)
	require.NoError(t, err)
	_, browser := startHandoff(t, routes, "invalid!", "")

	for _, row := range []struct {
		name, query string
		preAuth     *http.Cookie
	}{
		{"missing pre-auth cookie", "state=x&code=y", nil},
		{"expired pre-auth cookie", "state=expired-state&code=x", &http.Cookie{Name: preAuthCookieName, Value: signed, Path: preAuthPath, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}},
		{"provider refusal in browser mode", "error=access_denied", browser},
		{"app challenge without a cookie", "error=access_denied&app_challenge=" + challenge, nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?"+row.query, nil)
			if row.preAuth != nil {
				request.AddCookie(row.preAuth)
			}
			response := httptest.NewRecorder()
			routes.ServeHTTP(response, request)
			require.Equal(t, http.StatusFound, response.Code)
			require.Equal(t, "/login?app_signin=failed", response.Header().Get("Location"))
			var cleared bool
			for _, cookie := range response.Result().Cookies() {
				require.NotEqual(t, "web-session", cookie.Name)
				cleared = cleared || cookie.Name == preAuthCookieName && cookie.MaxAge == -1
			}
			require.True(t, cleared, "pre-auth cookie must be cleared")
		})
	}
}

func handoffRoutes(t *testing.T, op *stubOP, client *goredis.Client, publicOrigin, cookieDomain string) (http.Handler, *middleware.SessionConfig) {
	t.Helper()
	signing := key32()
	sc := &middleware.SessionConfig{
		Store: newMemStore(), CookieName: "web-session", CookieDomain: cookieDomain,
		Key: mustDecode(signing), IdleTTL: time.Hour, CookieSecure: true,
	}
	routes := chi.NewRouter()
	require.NoError(t, Routes(t.Context(), routes, Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		Session: sc, PreAuthKey: signing, AbsoluteTTL: 2 * time.Hour, Logger: zap.NewNop(),
		OIDC: config.OIDC{
			IssuerURL: op.srv.URL, ClientID: op.clientID, HTTPTimeout: time.Second,
			RedirectURI: "https://sandbox-alkem.io/api/auth/oidc/callback",
		},
		AppHandoffs: redisadapter.NewAppHandoffStore(client), KratosSessionCookieName: "kratos-app-fixture",
		PublicOrigin: publicOrigin,
	}))
	return routes, sc
}

func startHandoff(t *testing.T, routes http.Handler, challenge, referer string) (*url.URL, *http.Cookie) {
	t.Helper()
	response := requestAppLogin(t, routes, challenge, referer)
	if referer == "" && appChallengePattern.MatchString(challenge) {
		requireAppBrowserCleared(t, response)
	} else {
		require.Len(t, response.Header().Values("Set-Cookie"), 1)
	}
	return loginResult(t, response)
}

func requestAppLogin(t *testing.T, routes http.Handler, challenge, referer string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/auth/oidc/login?" + url.Values{"returnTo": {"/spaces"}, "app_challenge": {challenge}}.Encode()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Host = "alkem.io"
	request.Header.Set("X-Forwarded-Host", "sandbox-alkem.io")
	request.Header.Set("Forwarded", "host=sandbox-alkem.io")
	if referer != "" {
		request.Header.Set("Referer", referer)
	}
	response := httptest.NewRecorder()
	routes.ServeHTTP(response, request)
	require.Equal(t, http.StatusFound, response.Code)
	return response
}

func loginResult(t *testing.T, response *httptest.ResponseRecorder) (*url.URL, *http.Cookie) {
	t.Helper()
	redirect, err := url.Parse(response.Header().Get("Location"))
	require.NoError(t, err)
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == preAuthCookieName {
			return redirect, cookie
		}
	}
	t.Fatal("pre-auth cookie missing")
	return nil, nil
}

func finishHandoff(t *testing.T, routes http.Handler, authURL *url.URL, preAuth *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/auth/oidc/callback?" + url.Values{"state": {authURL.Query().Get("state")}, "code": {authURL.Query().Get("nonce")}}.Encode()
	callback := httptest.NewRequest(http.MethodGet, path, nil)
	callback.AddCookie(preAuth)
	result := httptest.NewRecorder()
	routes.ServeHTTP(result, callback)
	require.Equal(t, http.StatusFound, result.Code)
	return result
}

func requireAppBrowserCleared(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	var cleared bool
	for _, cookie := range response.Result().Cookies() {
		require.NotEqual(t, "web-session", cookie.Name)
		if cookie.Name == "kratos-app-fixture" {
			require.Equal(t, -1, cookie.MaxAge)
			require.Empty(t, cookie.Domain)
			require.Equal(t, "/", cookie.Path)
			cleared = true
		}
	}
	require.True(t, cleared)
}

func checkHandoffSession(t *testing.T, result *httptest.ResponseRecorder, store session.Store, sc *middleware.SessionConfig, issued session.Session) {
	t.Helper()
	require.Equal(t, http.StatusFound, result.Code)
	require.Equal(t, "/spaces", result.Header().Get("Location"))
	cookies := result.Result().Cookies()
	require.Len(t, cookies, 1)
	require.Equal(t, sc.CookieName, cookies[0].Name)
	sid, ok := middleware.VerifySessionCookie(cookies[0].Value, sc.Key)
	require.True(t, ok)
	record, err := store.Get(t.Context(), sid)
	require.NoError(t, err)
	require.Equal(t, issued.ActorID, record.ActorID)
	require.Equal(t, issued.CreatedAt, record.CreatedAt)
	require.Equal(t, issued.AbsoluteExpiresAt, record.AbsoluteExpiresAt)
}

func requireFailedHandoff(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusFound, response.Code)
	require.Equal(t, "/login?app_signin=failed", response.Header().Get("Location"))
	require.Empty(t, response.Header().Values("Set-Cookie"))
}

func TestAppSignInFollowsThePublicHost(t *testing.T) {
	addr := config.IntegrationRedisAddr()
	require.NotEmpty(t, addr, "REDIS_ADDR required")
	client := goredis.NewClient(&goredis.Options{Addr: addr})
	defer func() { require.NoError(t, client.Close()) }()
	op := newStubOP(t)
	op.authClaims = jwt.MapClaims{"acr": "aal2"}
	digest := sha256.Sum256([]byte("app-webview-proof"))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])

	for _, deployment := range []struct{ name, publicOrigin, cookieDomain, scheme string }{
		{"production host", "https://alkem.io", "", "io.alkem.app"},
		{"sandbox host", "https://sandbox-alkem.io", "", "io.alkem.app.sandbox"},
		{"host case and trailing slash", "https://Sandbox-Alkem.io/", "", "io.alkem.app.sandbox"},
		{"cookie domain of another mapped host", "https://sandbox-alkem.io", "alkem.io", "io.alkem.app.sandbox"},
		{"unmapped host with a mapped cookie domain", "https://acc-alkem.io", "sandbox-alkem.io", ""},
		{"dev host", "https://dev-alkem.io", "", ""},
		{"mapped host as a prefix", "https://sandbox-alkem.io.example.test", "", ""},
		{"subdomain covered by a mapped cookie domain", "https://app.alkem.io", "alkem.io", ""},
		{"local stack", "http://localhost:3400", "", ""},
		{"host without a scheme", "sandbox-alkem.io", "", ""},
		{"unset", "", "", ""},
	} {
		t.Run(deployment.name, func(t *testing.T) {
			routes, sc := handoffRoutes(t, op, client, deployment.publicOrigin, deployment.cookieDomain)
			login := requestAppLogin(t, routes, challenge, "")
			authURL, preAuth := loginResult(t, login)
			result := finishHandoff(t, routes, authURL, preAuth)
			target := result.Header().Get("Location")
			if deployment.scheme == "" {
				require.False(t, clearsKratosCookie(login), "login must stay an ordinary web sign-in")
				require.Equal(t, "/spaces", target)
				require.True(t, setsCookie(result, sc.CookieName), "callback must start the web session")
				return
			}
			require.True(t, clearsKratosCookie(login), "login must enter app mode")
			prefix := deployment.scheme + ":/auth/callback?code="
			require.Truef(t, strings.HasPrefix(target, prefix), "callback redirected to %q", target)
			require.False(t, setsCookie(result, sc.CookieName), "the browser must not receive the web session")
			t.Cleanup(func() {
				_ = client.Del(context.WithoutCancel(t.Context()), "alkemio:apphandoff:"+strings.TrimPrefix(target, prefix)).Err()
			})
		})
	}
}

func clearsKratosCookie(response *httptest.ResponseRecorder) bool {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "kratos-app-fixture" && cookie.MaxAge == -1 {
			return true
		}
	}
	return false
}

func setsCookie(response *httptest.ResponseRecorder, name string) bool {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == name && cookie.MaxAge >= 0 {
			return true
		}
	}
	return false
}
