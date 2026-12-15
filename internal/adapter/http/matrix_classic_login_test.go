package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestClassicSSOBindsStateAndReturnsToTheClientsOwnURL(t *testing.T) {
	h := classicLogin{key: make([]byte, 32), secure: true, maxBody: 16 << 10,
		oauth: oauth2.Config{ClientID: classicClient, RedirectURL: "https://matrix.test" + classicCallback,
			Endpoint: oauth2.Endpoint{AuthURL: "https://issuer.test/authorize"}}, devicePrefix: "urn:matrix:client:device:"}
	page := func(redirect string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, classicLoginPath+"/sso/redirect?redirectUrl="+url.QueryEscape(redirect), nil)
		h.redirect(w, r)
		return w
	}
	// decide shows the sign-in consent screen naming the destination, then posts the user's decision from it.
	decide := func(redirect, decision string) *httptest.ResponseRecorder {
		t.Helper()
		shown := page(redirect)
		require.Equal(t, http.StatusOK, shown.Code, redirect)
		require.Contains(t, shown.Body.String(), "Continue to "+signinDestination(redirect)+"?")
		require.Contains(t, shown.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'")
		require.Contains(t, shown.Body.String(), "Only continue if you started this sign-in and recognise this site.")
		require.NotContains(t, shown.Header().Get("Content-Security-Policy"), "form-action", "the sign-in must be able to end at the client's own redirect")
		require.Empty(t, shown.Header().Get("Location"), "nothing starts before the user decides")
		token := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(shown.Body.String())
		require.Len(t, token, 2)
		form := url.Values{"redirectUrl": {redirect}, "csrf": {token[1]}, "decision": {decision}}
		r := httptest.NewRequest(http.MethodPost, classicLoginPath+"/sso/redirect", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: signinConsentCookieName(token[1]), Value: token[1]}) //nolint:gosec // a request cookie in a test.
		w := httptest.NewRecorder()
		h.start(w, r)
		return w
	}
	start := func(redirect string) *httptest.ResponseRecorder { return decide(redirect, "continue") }
	stateCookie := func(w *httptest.ResponseRecorder) []*http.Cookie {
		var out []*http.Cookie
		for _, c := range w.Result().Cookies() {
			if c.Name == classicCookie {
				out = append(out, c)
			}
		}
		return out
	}
	cancelled := decide("element://connect", "cancel")
	require.Equal(t, http.StatusOK, cancelled.Code)
	require.Contains(t, cancelled.Body.String(), "Sign-in cancelled")
	require.Empty(t, stateCookie(cancelled), "a cancel starts no sign-in")
	require.Empty(t, cancelled.Header().Get("Location"))
	// Two consent pages loaded at the same time in a fresh browser: each has its own token, and both can be answered.
	first, second := page("element://connect?transaction_id=one"), page("element://connect?transaction_id=two")
	jar := append(first.Result().Cookies(), second.Result().Cookies()...)
	require.Len(t, jar, 2)
	require.NotEqual(t, jar[0].Name, jar[1].Name, "one cookie per page")
	for i, shown := range []*httptest.ResponseRecorder{first, second} {
		token := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(shown.Body.String())
		form := url.Values{"redirectUrl": {[]string{"element://connect?transaction_id=one", "element://connect?transaction_id=two"}[i]}, "csrf": {token[1]}, "decision": {"continue"}}
		r := httptest.NewRequest(http.MethodPost, classicLoginPath+"/sso/redirect", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range jar {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.start(w, r)
		require.Equal(t, http.StatusFound, w.Code, "page %d of two loaded together", i+1)
	}
	unconfirmed := httptest.NewRecorder()
	h.start(unconfirmed, httptest.NewRequest(http.MethodPost, classicLoginPath+"/sso/redirect",
		strings.NewReader(url.Values{"redirectUrl": {"element://connect"}, "decision": {"continue"}}.Encode())))
	require.Equal(t, http.StatusBadRequest, unconfirmed.Code, "a decision without the page's token is refused")
	for _, malformed := range []string{"", "/relative", "no-scheme"} {
		wrong := page(malformed)
		require.Equal(t, http.StatusBadRequest, wrong.Code, malformed)
		require.Empty(t, wrong.Header().Get("Location"), malformed)
	}
	begun := start("element://connect")
	require.Equal(t, http.StatusFound, begun.Code)
	location, err := url.Parse(begun.Header().Get("Location"))
	require.NoError(t, err)
	q := location.Query()
	state := q.Get("state")
	require.NotEmpty(t, state)
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.NotContains(t, begun.Header().Get("Location"), h.verifier(state))
	require.Equal(t, h.devicePrefix+h.device(state), q.Get("scope"))
	cookies := stateCookie(begun)
	require.Len(t, cookies, 1)
	require.True(t, cookies[0].HttpOnly && cookies[0].Secure)
	require.Equal(t, classicCallback, cookies[0].Path)
	// Classic's browser state shares the Web BFF pre-auth lifetime: 30 minutes on the cookie and in the signed state.
	require.Equal(t, 1800, cookies[0].MaxAge)
	begunState, err := h.parse(cookies[0].Value, "browser")
	require.NoError(t, err)
	require.Equal(t, state, begunState.ID)
	require.WithinDuration(t, time.Now().Add(30*time.Minute), begunState.ExpiresAt.Time, 5*time.Second)

	callback := func(state string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, classicCallback+"?code=provider-code&state="+url.QueryEscape(state), nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.callback(w, r)
		return w
	}
	require.Equal(t, http.StatusForbidden, callback(state, nil).Code)
	require.Equal(t, http.StatusForbidden, callback("different-state", cookies[0]).Code)
	lapsed, err := h.sign(classicState{App: "element://connect"}, state, "browser", -time.Minute)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, callback(state, h.cookie(lapsed, 60)).Code)
	completed := callback(state, cookies[0])
	require.Equal(t, http.StatusFound, completed.Code)
	redirect, err := url.Parse(completed.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "element", redirect.Scheme)
	require.Equal(t, "connect", redirect.Host)
	require.Equal(t, "no-referrer", completed.Header().Get("Referrer-Policy"))
	token := redirect.Query().Get("loginToken")
	exchanged, err := h.parse(token, "login")
	require.NoError(t, err)
	require.Equal(t, "provider-code", exchanged.Code)
	require.Equal(t, state, exchanged.ID)
	_, err = h.parse(token, "browser")
	require.Error(t, err)
	_, err = h.parse(cookies[0].Value, "login")
	require.Error(t, err)

	// Every stock Classic client's own link, taken as given: the token joins it with its query and fragment kept.
	for _, link := range []string{"element://connect?transaction_id=3F2504E0", "element://vector/webapp/?element-desktop-ssoid=6dfb8668",
		"https://app.element.io/#/room/!r:server", "https://chat.example.org/element/", "element://connect?transaction_id=a;b#finish"} {
		s := start(link)
		require.Equal(t, http.StatusFound, s.Code, link)
		at, err := url.Parse(s.Header().Get("Location"))
		require.NoError(t, err)
		done := callback(at.Query().Get("state"), stateCookie(s)[0])
		require.Equal(t, http.StatusFound, done.Code, link)
		target, err := url.Parse(done.Header().Get("Location"))
		require.NoError(t, err)
		original, _ := url.Parse(link)
		require.Equal(t, original.Scheme+original.Host+original.Path+original.Fragment, target.Scheme+target.Host+target.Path+target.Fragment)
		kept, token, _ := strings.Cut(target.RawQuery, "loginToken=")
		require.Equal(t, original.RawQuery, strings.TrimSuffix(kept, "&"), "the client's own query is kept byte for byte")
		require.NotEmpty(t, token)
	}

	login := func(body string) int {
		t.Helper()
		w := httptest.NewRecorder()
		h.login(w, httptest.NewRequest(http.MethodPost, classicLoginPath, strings.NewReader(body)))
		return w.Code
	}
	require.Equal(t, http.StatusBadRequest, login(`{"type":"m.login.password","password":"invalid"}`))
	expired, err := h.sign(classicState{Code: "provider-code"}, state, "login", -time.Minute)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, login(`{"type":"m.login.token","token":"`+expired+`"}`))
}

type classicAuthenticator func(context.Context, string) (*app.MatrixPrincipal, error)

func (a classicAuthenticator) Authenticate(ctx context.Context, token string) (*app.MatrixPrincipal, error) {
	return a(ctx, token)
}

func TestClassicLoginExchangesTheCodeForItsBoundDevice(t *testing.T) {
	ctx := t.Context()
	h := classicLogin{
		oauth: oauth2.Config{ClientID: classicClient, RedirectURL: "https://matrix.test" + classicCallback},
		ids:   matrixclient.MatrixIDs{Server: "matrix.test"},
		key:   make([]byte, 32), maxBody: 16 << 10,
	}
	loginToken, err := h.sign(classicState{Code: "oidc-code"}, "browser-state", "login", time.Minute)
	require.NoError(t, err)
	device := h.device("browser-state")
	actor := uuid.New()
	h.provider = classicAuthenticator(func(_ context.Context, token string) (*app.MatrixPrincipal, error) {
		switch token {
		case "oidc-token":
			return &app.MatrixPrincipal{EffectiveID: actor, DeviceID: device, ClientID: classicClient}, nil
		case "other-device":
			return &app.MatrixPrincipal{EffectiveID: actor, DeviceID: "other-device", ClientID: classicClient}, nil
		default:
			return nil, domain.ErrConflict
		}
	})
	for _, tc := range []struct {
		name     string
		upstream int
		reply    string
		want     int
	}{
		{"bound device", 200, `{"access_token":"oidc-token","token_type":"Bearer"}`, 200},
		{"replayed code", 400, `{"error":"invalid_grant"}`, 403},
		{"issuer outage", 503, `{"error":"temporarily_unavailable"}`, 503},
		{"other device", 200, `{"access_token":"other-device","token_type":"Bearer"}`, 403},
		{"device lookup outage", 200, `{"access_token":"directory-down","token_type":"Bearer"}`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil || r.Form.Get("code") != "oidc-code" ||
					r.Form.Get("code_verifier") != h.verifier("browser-state") || r.Form.Get("redirect_uri") != h.oauth.RedirectURL ||
					r.Form.Get("client_id") != classicClient {
					http.Error(w, "invalid exchange", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.upstream)
				_, _ = w.Write([]byte(tc.reply))
			}))
			t.Cleanup(issuer.Close)
			h.oidc = &oidcClient{httpClient: issuer.Client()}
			h.oauth.Endpoint = oauth2.Endpoint{TokenURL: issuer.URL, AuthStyle: oauth2.AuthStyleInParams}
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, classicLoginPath, strings.NewReader(
				fmt.Sprintf(`{"type":"m.login.token","token":%q,"initial_device_display_name":"Element"}`, loginToken)))
			h.login(w, r)
			require.Equal(t, tc.want, w.Code, w.Body.String())
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			if tc.want == http.StatusOK {
				require.JSONEq(t, fmt.Sprintf(`{"user_id":%q,"device_id":%q,"access_token":"oidc-token"}`, h.ids.User(actor), device), w.Body.String())
			}
		})
	}
}

type classicClients struct {
	row *app.OIDCClientRow
	err error
}

func (c classicClients) OIDCClients(context.Context) ([]app.OIDCClientRow, error) {
	if c.row == nil {
		return nil, c.err
	}
	return []app.OIDCClientRow{*c.row}, nil
}

func (c classicClients) OIDCClient(_ context.Context, _ string) (*app.OIDCClientRow, error) {
	return c.row, c.err
}

func TestClassicLoginMountRequiresTheDeclaredPublicClient(t *testing.T) {
	row := app.OIDCClientRow{
		Client: app.HydraClient{
			GrantTypes: []string{"authorization_code"}, RedirectURIs: []string{"https://matrix.test" + classicCallback},
			TokenEndpointAuthMethod: "none",
		},
		Consent: app.ConsentRule{DevicePrefix: "urn:matrix:client:device:"},
	}
	router := chi.NewRouter()
	var deps Deps
	deps.OIDCProvider = &app.OIDCProvider{Clients: classicClients{err: domain.ErrNotFound}}
	oidc := &oidcClient{}
	key := make([]byte, 32)
	require.NoError(t, mountClassicLogin(t.Context(), router, deps, oidc, key))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, classicLoginPath, nil))
	require.Equal(t, http.StatusNotFound, w.Code)
	deps.Matrix.ServerName = "matrix.test"
	require.NoError(t, mountClassicLogin(t.Context(), router, deps, oidc, key))
	deps.OIDCProvider.Clients = classicClients{err: domain.ErrConflict}
	require.ErrorIs(t, mountClassicLogin(t.Context(), router, deps, oidc, key), domain.ErrConflict)
	deps.OIDCProvider.Clients = classicClients{row: &row}
	require.ErrorIs(t, mountClassicLogin(t.Context(), router, deps, oidc, nil), domain.ErrInvalid)
	row.Client.RedirectURIs[0] = "https://matrix.test/other"
	require.ErrorIs(t, mountClassicLogin(t.Context(), router, deps, oidc, key), domain.ErrInvalid)
	row.Client.RedirectURIs[0] = "https://matrix.test" + classicCallback
	require.NoError(t, mountClassicLogin(t.Context(), router, deps, oidc, key))
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, classicLoginPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"flows":[{"type":"m.login.sso"},{"type":"m.login.token"}]}`, w.Body.String())
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodOptions, classicLoginPath, nil))
	require.Equal(t, http.StatusNoContent, w.Code)
}

func TestMountedClassicLoginRejectsAnInvalidCallbackDeclaration(t *testing.T) {
	op := newStubOP(t)
	deps := Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement,
		OIDC:               config.OIDC{IssuerURL: op.srv.URL, ClientID: "alkemio-web-go", RedirectURI: "https://matrix.test/api/auth/oidc/callback", HTTPTimeout: time.Second},
		Logger:             zap.NewNop(),
		PreAuthKey:         key32(),
		Session:            &middleware.SessionConfig{Store: newMemStore()},
		OIDCProvider: &app.OIDCProvider{Clients: classicClients{row: &app.OIDCClientRow{
			Client:  app.HydraClient{TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code"}, RedirectURIs: []string{"https://matrix.test/other"}},
			Consent: app.ConsentRule{DevicePrefix: devPrefix},
		}}},
	}
	deps.Matrix.ServerName = "matrix.test"
	require.ErrorIs(t, Routes(t.Context(), chi.NewRouter(), deps), domain.ErrInvalid)
}

func TestSigninDestinationNamesWhereTheBrowserReturns(t *testing.T) {
	for raw, want := range map[string]string{
		"https://app.element.io/#/room/!x:localhost":              "app.element.io",
		"element://vector/webapp/?element-desktop-ssoid=6dfb8668": "element://vector/webapp/",
		"element://connect?transaction_id=3F2504E0":               "element://connect",
		"io.element.android:/":                                    "io.element.android:/",
		"io.element:/callback?x=1":                                "io.element:/callback",
	} {
		require.Equal(t, want, signinDestination(raw), raw)
	}
}

func TestSigninConsentCookieIsPerPageAndFollowsTheSecureSetting(t *testing.T) {
	render := func(secure bool) *http.Cookie {
		w := httptest.NewRecorder()
		renderSigninConsent(w, signinConsentView{Heading: "Continue to x?", Action: "/api/oidc/consent"}, secure)
		require.Len(t, w.Result().Cookies(), 1)
		return w.Result().Cookies()[0]
	}
	require.True(t, render(true).Secure)
	require.False(t, render(false).Secure)
	a, b := render(true), render(true)
	require.NotEqual(t, a.Value, b.Value, "each page view has its own token")
	require.Equal(t, signinConsentCookieName(a.Value), a.Name)
	require.NotEqual(t, a.Name, b.Name, "and its own cookie, so neither overwrites the other")
	require.Zero(t, a.MaxAge, "a session cookie: no expiry of its own")
}
