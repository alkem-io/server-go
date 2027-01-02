package http

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
)

// A browser signed in before a cookie domain was configured keeps its session cookies as host-only cookies. Once the
// deployment sets a domain, the cookie set at that domain is a second cookie with the same name and the browser sends
// both. These tests hold such a browser against the real handlers and check that every answer expires the stale
// host-only copy, keeps a live domain copy, and changes nothing when no domain is configured.

const (
	cookieDomainFixture = "acc.test"
	kratosCookieFixture = "kratos_session_fixture"
)

func domainRoutes(t *testing.T, domain string) (http.Handler, *middleware.SessionConfig) {
	t.Helper()
	op := newStubOP(t)
	signing := key32()
	sc := &middleware.SessionConfig{
		Store: newMemStore(), CookieName: "alkemio_session", CookieDomain: domain, CookieSecure: true,
		Key: mustDecode(signing), IdleTTL: time.Hour,
	}
	routes := chi.NewRouter()
	require.NoError(t, Routes(t.Context(), routes, Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		Session: sc, Offers: &app.OfferService{Sessions: sc.Store}, PreAuthKey: signing, AbsoluteTTL: 2 * time.Hour, Logger: zap.NewNop(),
		OIDC: config.OIDC{
			IssuerURL: op.srv.URL, ClientID: op.clientID, HTTPTimeout: time.Second,
			RedirectURI: "https://acc.test/api/auth/oidc/callback",
		},
		KratosSessionCookieName: kratosCookieFixture,
	}))
	return routes, sc
}

// liveCookie stores a live session and returns its signed cookie value.
func liveCookie(t *testing.T, sc *middleware.SessionConfig) string {
	t.Helper()
	now := time.Now()
	sid, err := sc.Store.Create(t.Context(), &session.Session{
		ActorID: uuid.New(), Sub: uuid.New(), CreatedAt: now.Unix(), IDToken: "id-token",
		ExpiresAt: now.Add(time.Hour).Unix(), AbsoluteExpiresAt: now.Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	return middleware.SignSession(sid, sc.Key)
}

// endedCookie is a correctly signed cookie whose session no longer exists, like the one a sign-out left behind.
func endedCookie(sc *middleware.SessionConfig) string {
	return middleware.SignSession(uuid.NewString(), sc.Key)
}

// expired lists the domains at which the response expires the named cookie; "" is the host-only copy.
func expired(response *httptest.ResponseRecorder, name string) []string {
	var domains []string
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == name && cookie.MaxAge < 0 {
			domains = append(domains, cookie.Domain)
		}
	}
	return domains
}

func serve(handler http.Handler, path, cookieHeader string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if cookieHeader != "" {
		request.Header.Set("Cookie", cookieHeader)
	}
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func hydraLogin(t *testing.T, sc *middleware.SessionConfig) http.Handler {
	t.Helper()
	fh := newFakeHydra(t)
	op := &oidcProviderHandlers{
		svc:    &app.OIDCProvider{Hydra: hydra.NewClient(fh.srv.URL, fh.srv.URL), Logger: zap.NewNop()},
		logger: zap.NewNop(), sc: sc, kratosCookieName: kratosCookieFixture,
	}
	return http.HandlerFunc(op.login)
}

// After a sign-out left the stale host-only cookie behind, a new sign-in adds a domain cookie and every request
// carries both. The request is still refused, but only the host-only copy is expired, so the next request resolves.
func TestDuplicateSessionCookiesExpireOnlyTheHostOnlyCopy(t *testing.T) {
	_, sc := domainRoutes(t, cookieDomainFixture)
	var admitted app.ActorContext
	auth := middleware.Auth(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}, zap.NewNop(),
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { admitted = app.ActorFrom(r.Context()) }))
	fresh := liveCookie(t, sc)

	both := serve(auth, "/graphql", "alkemio_session="+endedCookie(sc)+"; alkemio_session="+fresh)
	require.Equal(t, http.StatusUnauthorized, both.Code, "duplicate cookies are never resolved in the same request")
	require.Equal(t, []string{""}, expired(both, sc.CookieName), "only the host-only copy may be expired")

	next := serve(auth, "/graphql", "alkemio_session="+fresh)
	require.Equal(t, http.StatusOK, next.Code)
	require.True(t, admitted.Authentication.Authenticated, "the domain cookie must survive and resolve")
}

// The session-management endpoints read the first cookie, which is the stale one. They too expire only that copy.
func TestSessionEndpointsWithDuplicateCookiesExpireOnlyTheHostOnlyCopy(t *testing.T) {
	routes, sc := domainRoutes(t, cookieDomainFixture)
	header := "alkemio_session=" + endedCookie(sc) + "; alkemio_session=" + liveCookie(t, sc)
	for _, path := range []string{"/api/auth/oidc/id-token-hint", "/api/auth/oidc/refresh"} {
		response := serve(routes, path, header)
		require.Equal(t, http.StatusUnauthorized, response.Code, path)
		require.Equal(t, []string{""}, expired(response, sc.CookieName), path)
	}
}

// A single unusable cookie is expired at the domain and as a host-only cookie, so whichever copy the browser holds
// is gone and the next sign-in cannot meet a leftover.
func TestUnusableSessionCookieExpiresEveryCopy(t *testing.T) {
	routes, sc := domainRoutes(t, cookieDomainFixture)
	response := serve(routes, "/api/auth/oidc/id-token-hint", "alkemio_session="+endedCookie(sc))
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.ElementsMatch(t, []string{cookieDomainFixture, ""}, expired(response, sc.CookieName))
}

// Sign-out from a browser holding the host-only cookie must expire it, not only the domain copy, and must expire the
// host-only Kratos cookie that Kratos's own logout leaves behind. The Kratos domain cookie is Kratos's to end.
func TestLogoutExpiresHostOnlySessionCookies(t *testing.T) {
	routes, sc := domainRoutes(t, cookieDomainFixture)
	for name, value := range map[string]string{"live session": liveCookie(t, sc), "ended session": endedCookie(sc)} {
		t.Run(name, func(t *testing.T) {
			response := serve(routes, "/api/auth/oidc/logout", "alkemio_session="+value+"; "+kratosCookieFixture+"=stale")
			require.Equal(t, http.StatusFound, response.Code)
			require.ElementsMatch(t, []string{cookieDomainFixture, ""}, expired(response, sc.CookieName))
			require.Equal(t, []string{""}, expired(response, kratosCookieFixture))
		})
	}
	response := serve(routes, "/api/auth/oidc/logout", kratosCookieFixture+"=stale")
	require.Equal(t, []string{""}, expired(response, kratosCookieFixture), "a logout without a Core cookie still drops the stale Kratos copy")
}

// The Hydra login step forwards the browser's cookies to Kratos, which reads the first Kratos session cookie. When the
// stale host-only copy shadows the live one, the step expires the host-only copy and leaves the domain one alone.
func TestHydraLoginExpiresAShadowingKratosCookie(t *testing.T) {
	_, sc := domainRoutes(t, cookieDomainFixture)
	login := hydraLogin(t, sc)
	path := "/api/oidc/login?" + url.Values{"login_challenge": {"unknown"}}.Encode()

	shadowed := serve(login, path, kratosCookieFixture+"=stale; "+kratosCookieFixture+"=live")
	require.Equal(t, []string{""}, expired(shadowed, kratosCookieFixture))

	single := serve(login, path, kratosCookieFixture+"=live")
	require.Empty(t, expired(single, kratosCookieFixture), "a single Kratos cookie is never touched")
}

// Without a configured domain the host-only cookie is the live one: nothing beyond the one clear is written.
func TestNoCookieDomainKeepsTheSingleClear(t *testing.T) {
	routes, sc := domainRoutes(t, "")
	hint := serve(routes, "/api/auth/oidc/id-token-hint", "alkemio_session="+endedCookie(sc)+"; alkemio_session="+liveCookie(t, sc))
	require.Equal(t, []string{""}, expired(hint, sc.CookieName))
	require.Len(t, hint.Header().Values("Set-Cookie"), 1)

	logout := serve(routes, "/api/auth/oidc/logout", "alkemio_session="+liveCookie(t, sc)+"; "+kratosCookieFixture+"=stale")
	require.Equal(t, []string{""}, expired(logout, sc.CookieName))
	require.Empty(t, expired(logout, kratosCookieFixture))

	login := serve(hydraLogin(t, sc), "/api/oidc/login?login_challenge=unknown", kratosCookieFixture+"=a; "+kratosCookieFixture+"=b")
	require.Empty(t, expired(login, kratosCookieFixture))
}

// A sign-in from a browser still holding the stale host-only cookie must leave it a single usable cookie: the callback
// sets the domain cookie and expires the host-only copy in the same answer.
func TestSignInCallbackExpiresTheStaleHostOnlyCopy(t *testing.T) {
	routes, sc := domainRoutes(t, cookieDomainFixture)
	login := serve(routes, "/api/auth/oidc/login?returnTo=%2F", "")
	require.Equal(t, http.StatusFound, login.Code)
	authorize, err := url.Parse(login.Header().Get("Location"))
	require.NoError(t, err)
	header := "alkemio_session=" + endedCookie(sc)
	for _, cookie := range login.Result().Cookies() {
		header += "; " + cookie.Name + "=" + cookie.Value
	}
	q := authorize.Query()
	callback := serve(routes, "/api/auth/oidc/callback?"+url.Values{"state": {q.Get("state")}, "code": {q.Get("nonce")}}.Encode(), header)
	require.Equal(t, http.StatusFound, callback.Code, callback.Body.String())
	require.Equal(t, []string{""}, expired(callback, sc.CookieName), "the stale host-only copy is expired")
	var issued []string
	for _, cookie := range callback.Result().Cookies() {
		if cookie.Name == sc.CookieName && cookie.MaxAge > 0 {
			issued = append(issued, cookie.Domain)
		}
	}
	require.Equal(t, []string{cookieDomainFixture}, issued, "the new session is set at the domain")
	headers := callback.Header().Values("Set-Cookie")
	var order []string
	for _, header := range headers {
		if strings.HasPrefix(header, sc.CookieName+"=") {
			order = append(order, header)
		}
	}
	require.Len(t, order, 2)
	require.Contains(t, order[0], "Max-Age=0", "the host-only expiry comes first, so a browser that reads both as one cookie keeps the new session")
	require.NotContains(t, order[0], "Domain=")
	require.Contains(t, order[1], "Domain="+cookieDomainFixture)
}

// Sign-out from a browser sending the stale host-only copy first ends the live session, not only the cookies.
func TestLogoutWithDuplicateCookiesEndsTheLiveSession(t *testing.T) {
	routes, sc := domainRoutes(t, cookieDomainFixture)
	live := liveCookie(t, sc)
	response := serve(routes, "/api/auth/oidc/logout", "alkemio_session="+endedCookie(sc)+"; alkemio_session="+live)
	require.Equal(t, http.StatusFound, response.Code)
	require.ElementsMatch(t, []string{cookieDomainFixture, ""}, expired(response, sc.CookieName))
	sid, ok := middleware.VerifySessionCookie(live, sc.Key)
	require.True(t, ok)
	_, err := sc.Store.Get(t.Context(), sid)
	require.Error(t, err, "the live session must be ended")
}
