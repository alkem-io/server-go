package http

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

const (
	matrixAccountTestOrigin = "https://matrix.test"
	matrixAccountTestCookie = "ory_kratos_session"
)

type matrixAccountSessions map[string]identity.Session

func (s matrixAccountSessions) Session(_ context.Context, cookie string) (*identity.Session, error) {
	session, ok := s[cookie]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return &session, nil
}

type matrixAccountHarness struct {
	*oidcHarness
	router   chi.Router
	deps     Deps
	sessions matrixAccountSessions
}

func newMatrixAccountHarness(t *testing.T) *matrixAccountHarness {
	t.Helper()
	h := newOIDCHarness(t)
	sessions := make(matrixAccountSessions)
	h.svc.Sessions = sessions
	actor := &app.ActorResolver{Actors: h.store}
	op := newStubOP(t)
	d := Deps{
		SecondFactorWays: zeroSecondFactorWays, SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake, PreAuthKey: key32(),
		OIDC: config.OIDC{IssuerURL: op.srv.URL, ClientID: "alkemio-web-go",
			RedirectURI: matrixAccountTestOrigin + "/api/auth/oidc/callback", HTTPTimeout: time.Second},
		Matrix: config.Matrix{ServerName: "matrix.test", PublicHomeserverURL: matrixAccountTestOrigin,
			MaxRequestBytes: 65536, Sync: config.MatrixSync{TokenKey: key32()}},
		Logger: zaptest.NewLogger(t), OIDCProvider: h.svc, KratosSessionCookieName: matrixAccountTestCookie,
		Session:               &middleware.SessionConfig{Store: newMemStore(), CookieName: "alkemio_session", Key: mustDecode(key32()), IdleTTL: time.Hour},
		MatrixDeviceDirectory: h.store, MatrixBrowserActor: actor.Resolve, PublicOrigin: matrixAccountTestOrigin,
	}
	r := chi.NewRouter()
	require.NoError(t, Routes(t.Context(), r, d))
	return &matrixAccountHarness{oidcHarness: h, router: r, deps: d, sessions: sessions}
}

func (h *matrixAccountHarness) browserUser(email string) (actor, subject uuid.UUID, cookie string) {
	h.t.Helper()
	subject, cookie = h.user(email)
	actor, err := h.identity.Linked(h.t.Context(), subject)
	require.NoError(h.t, err)
	h.session(cookie, subject, time.Now().Add(-time.Hour))
	return actor, subject, cookie
}

func (h *matrixAccountHarness) session(cookie string, subject uuid.UUID, at time.Time) {
	h.sessions[matrixAccountTestCookie+"="+cookie] = identity.Session{
		IdentityID: subject, AuthenticatedAt: at, Assurance: "aal1", Methods: []string{"password"},
	}
}

func (h *matrixAccountHarness) grant(actor, subject uuid.UUID, device string) app.DeviceGrant {
	h.t.Helper()
	grant := app.DeviceGrant{RequesterID: actor, EffectiveID: actor, Subject: subject, DeviceID: device,
		DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: uuid.New()}}
	ctx := app.WithActor(h.t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := h.svc.Devices.ClaimDeviceGrant(ctx, grant)
	require.NoError(h.t, err)
	require.NoError(h.t, h.svc.Devices.PromoteDeviceGrant(ctx, grant))
	h.hydra.family(subject, grant.ConsentRequestID)
	return grant
}

func deviceAction(action, id string) string {
	return matrixDeviceManagementPath + "?" + url.Values{"action": {action}, "device_id": {id}}.Encode()
}

func (h *matrixAccountHarness) request(method, path, cookie string, form url.Values, status int) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != "" {
		r.Header.Set("Cookie", cookie)
	}
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, r)
	require.Equal(h.t, status, response.Code, "%s account management: %s", method, response.Body.String())
	return response
}

func (h *matrixAccountHarness) get(path, cookie string, status int) *httptest.ResponseRecorder {
	h.t.Helper()
	if cookie != "" {
		cookie = matrixAccountTestCookie + "=" + cookie
	}
	return h.request(http.MethodGet, path, cookie, nil, status)
}

func (h *matrixAccountHarness) loginReturn(response *httptest.ResponseRecorder, refresh bool) *url.URL {
	h.t.Helper()
	login, err := url.Parse(response.Header().Get("Location"))
	require.NoError(h.t, err)
	require.Equal(h.t, h.svc.KratosLoginURL, login.Scheme+"://"+login.Host+login.Path)
	require.Equal(h.t, refresh, login.Query().Get("refresh") == "true")
	back, err := url.Parse(login.Query().Get("return_to"))
	require.NoError(h.t, err)
	require.Equal(h.t, matrixAccountTestOrigin, back.Scheme+"://"+back.Host)
	require.Equal(h.t, matrixDeviceManagementPath, back.Path)
	return back
}

func (h *matrixAccountHarness) providerDeletes() []string {
	h.hydra.mu.Lock()
	defer h.hydra.mu.Unlock()
	return slices.Clone(h.hydra.deleted)
}

func TestMatrixAccountDeviceDirectoryAndMetadata(t *testing.T) {
	h := newMatrixAccountHarness(t)
	actor, subject, cookie := h.browserUser("device-owner@example.test")
	otherActor, otherSubject, otherCookie := h.browserUser("device-other@example.test")
	h.grant(actor, subject, "OWN<DEVICE>")
	h.grant(actor, otherSubject, "FOREIGN-SUBJECT")
	h.grant(otherActor, otherSubject, "FOREIGN-ACTOR")

	h.hydra.mu.Lock()
	h.svc.Issuer, h.svc.RegisterURL = "https://hydra.test/", matrixAccountTestOrigin+"/api/oidc/register"
	h.hydra.discovery = map[string]any{
		"issuer": h.svc.Issuer, "authorization_endpoint": h.svc.Issuer + "oauth2/auth",
		"token_endpoint": h.svc.Issuer + "oauth2/token", "revocation_endpoint": h.svc.Issuer + "oauth2/revoke",
		"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query", "fragment"},
		"grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"},
	}
	h.hydra.mu.Unlock()
	md := h.get("/_matrix/client/v1/auth_metadata", "", http.StatusOK)
	var metadata map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(md.Body.Bytes(), &metadata))
	require.JSONEq(t, `"https://matrix.test/api/oidc/matrix/devices"`, string(metadata["account_management_uri"]))
	require.JSONEq(t, `["org.matrix.devices_list","org.matrix.device_view","org.matrix.device_delete"]`,
		string(metadata["account_management_actions_supported"]))

	list := h.get(matrixDeviceManagementPath, cookie, http.StatusOK)
	require.Equal(t, "no-store", list.Header().Get("Cache-Control"))
	require.Equal(t, "no-referrer", list.Header().Get("Referrer-Policy"))
	require.Contains(t, list.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'")
	require.Contains(t, list.Header().Get("Content-Security-Policy"), "form-action 'self'", "the device page keeps its form-action")
	require.Contains(t, list.Body.String(), "OWN&lt;DEVICE&gt;")
	require.NotContains(t, list.Body.String(), "FOREIGN-")
	path := deviceAction(matrixDeviceViewAction, "OWN<DEVICE>")
	other := h.get(path, otherCookie, http.StatusNotFound)
	require.NotContains(t, other.Body.String(), "OWN")
	require.Contains(t, h.get(path, cookie, http.StatusOK).Body.String(), "OWN&lt;DEVICE&gt;")
	back := h.loginReturn(h.get(path, "", http.StatusFound), false)
	require.Equal(t, path, back.RequestURI())
	for _, id := range []string{"FOREIGN-SUBJECT", "UNKNOWN", "FOREIGN-ACTOR"} {
		h.get(deviceAction(matrixDeviceDeleteAction, id), cookie, http.StatusNotFound)
	}
	for _, invalid := range []string{deviceAction("unsupported", "OWN<DEVICE>"),
		deviceAction(matrixDeviceViewAction, ""), path + "&device_id=SECOND"} {
		h.get(invalid, cookie, http.StatusBadRequest)
	}
	require.Empty(t, h.providerDeletes())
}

var matrixAccountProof = regexp.MustCompile(`name="proof" value="([^"]+)"`)

func TestMatrixAccountDeviceRemovalConfirmsOnlyTheIntendedFamily(t *testing.T) {
	h := newMatrixAccountHarness(t)
	actor, subject, cookie := h.browserUser("removing-device@example.test")
	otherActor, otherSubject, otherCookie := h.browserUser("keeping-device@example.test")
	target := h.grant(actor, subject, "OWN")
	other := h.grant(otherActor, otherSubject, "OTHER")
	cookieHeader := matrixAccountTestCookie + "=" + cookie
	path := deviceAction(matrixDeviceDeleteAction, target.DeviceID)
	back := h.loginReturn(h.get(path, cookie, http.StatusFound), true)
	session := back.Query().Get("session")
	require.NotEmpty(t, session)
	require.Equal(t, back, h.loginReturn(h.get(back.RequestURI(), cookie, http.StatusFound), true))
	require.Equal(t, back, h.loginReturn(h.get(back.RequestURI(), "", http.StatusFound), false))
	h.get(back.RequestURI(), otherCookie, http.StatusForbidden)
	h.get(matrixDeviceManagementPath+"?session=malformed", cookie, http.StatusForbidden)
	h.request(http.MethodPost, matrixDeviceManagementPath, cookieHeader, url.Values{"session": {session}}, http.StatusBadRequest)
	h.request(http.MethodPost, matrixDeviceManagementPath, cookieHeader, url.Values{"session": {session}, "proof": {"x", "y"}}, http.StatusBadRequest)
	h.request(http.MethodGet, back.RequestURI(), cookieHeader+"; "+cookieHeader, nil, http.StatusForbidden)
	h.request(http.MethodGet, back.RequestURI(), matrixAccountTestCookie+"=", nil, http.StatusForbidden)

	fresh := time.Now().Add(time.Second)
	h.session(cookie, subject, fresh)
	h.session("same-account-other-cookie", subject, fresh)
	formPage := h.get(back.RequestURI(), cookie, http.StatusOK)
	proofField := matrixAccountProof.FindStringSubmatch(formPage.Body.String())
	require.Len(t, proofField, 2)
	proof := url.Values{"session": {session}, "proof": {proofField[1]}}
	post := func(c string, status int) *httptest.ResponseRecorder {
		return h.request(http.MethodPost, matrixDeviceManagementPath, matrixAccountTestCookie+"="+c, proof, status)
	}
	post(otherCookie, http.StatusForbidden)
	post("same-account-other-cookie", http.StatusForbidden)
	h.session(cookie, subject, fresh.Add(-time.Hour))
	post(cookie, http.StatusForbidden)
	h.session(cookie, subject, fresh)
	h.get(back.RequestURI(), cookie, http.StatusOK)
	require.Empty(t, h.providerDeletes(), "GET and rejected confirmations never call the issuer")

	h.hydra.mu.Lock()
	h.hydra.deleteErr = true
	h.hydra.mu.Unlock()
	post(cookie, http.StatusServiceUnavailable)
	require.Empty(t, h.providerDeletes())
	h.hydra.mu.Lock()
	h.hydra.deleteErr, h.hydra.stuck = false, true
	h.hydra.mu.Unlock()
	post(cookie, http.StatusServiceUnavailable)
	require.True(t, h.hydra.listed(subject, target.ConsentRequestID))
	require.Contains(t, h.get(matrixDeviceManagementPath, cookie, http.StatusOK).Body.String(), target.DeviceID)
	h.hydra.mu.Lock()
	h.hydra.stuck = false
	h.hydra.mu.Unlock()
	require.Contains(t, post(cookie, http.StatusOK).Body.String(), "Device removal complete")
	require.False(t, h.hydra.listed(subject, target.ConsentRequestID))
	require.True(t, h.hydra.listed(otherSubject, other.ConsentRequestID))
	row, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(t.Context()), actor, target.DeviceID)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantRevoked, row.State)
	h.get(path, cookie, http.StatusNotFound)
	require.Contains(t, h.get(deviceAction(matrixDeviceListAction, ""), cookie, http.StatusOK).Body.String(), "No active Matrix devices")
	require.Contains(t, post(cookie, http.StatusOK).Body.String(), "Device removal complete")
	family := hex.EncodeToString(target.ConsentRequestID[:])
	require.Equal(t, []string{family, family}, h.providerDeletes(), "an already-terminal retry never deletes again")
}

func TestMatrixAccountAsksForTheSecondStepWhenTheSessionOwesIt(t *testing.T) {
	h := newMatrixAccountHarness(t)
	actor, subject, cookie := h.browserUser("second-step@example.test")
	h.grant(actor, subject, "OWN")
	session := h.loginReturn(h.get(deviceAction(matrixDeviceDeleteAction, "OWN"), cookie, http.StatusFound), true).Query().Get("session")
	h.svc.Sessions = kratos.NewClient(h.kratos.srv.URL, h.kratos.srv.URL)
	h.kratos.fail = http.StatusForbidden
	for _, path := range []string{matrixDeviceManagementPath, matrixDeviceManagementPath + "?session=" + url.QueryEscape(session)} {
		h.kratos.raw = `{"error":{"id":"security_csrf_violation","code":403,"status":"Forbidden"}}`
		response := h.get(path, cookie, http.StatusFound)
		require.Equal(t, path, h.loginReturn(response, false).RequestURI())
		require.NotContains(t, response.Header().Get("Location"), "aal=", "another 403 is no live session")
		h.kratos.raw = kratosSecondStepOwed
		response = h.get(path, cookie, http.StatusFound)
		require.Equal(t, path, h.loginReturn(response, false).RequestURI())
		require.Contains(t, response.Header().Get("Location"), "aal=aal2")
	}
	h.request(http.MethodPost, matrixDeviceManagementPath, matrixAccountTestCookie+"="+cookie,
		url.Values{"session": {session}, "proof": {"x"}}, http.StatusNotFound)
}

type matrixUnavailableDirectory struct{}

func (matrixUnavailableDirectory) LiveMatrixDeviceIDs(context.Context) ([]string, error) {
	return nil, domain.ErrUnavailable
}

type interruptedMatrixPage struct{ *httptest.ResponseRecorder }

func (interruptedMatrixPage) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestMatrixAccountDeviceManagementDependencyFailures(t *testing.T) {
	h := newMatrixAccountHarness(t)
	_, _, cookie := h.browserUser("device-dependencies@example.test")
	h.deps.Matrix.Sync.TokenKey = ""
	_, err := mountMatrixDeviceManagement(chi.NewRouter(), h.deps)
	require.Error(t, err)
	h.deps.Matrix.Sync.TokenKey = key32()
	h.deps.MatrixDeviceDirectory = matrixUnavailableDirectory{}
	h.router = chi.NewRouter()
	_, err = mountMatrixDeviceManagement(h.router, h.deps)
	require.NoError(t, err)
	h.get(matrixDeviceManagementPath, cookie, http.StatusServiceUnavailable)

	h.deps.MatrixDeviceDirectory = h.store
	h.router = chi.NewRouter()
	_, err = mountMatrixDeviceManagement(h.router, h.deps)
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodGet, matrixDeviceManagementPath, nil)
	r.Header.Set("Cookie", matrixAccountTestCookie+"="+cookie)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(interruptedMatrixPage{w}, r)
	require.Empty(t, w.Body.String())
}

func TestMatrixDeviceConfirmationRequiresFreshProviderAuthenticationAndTheSameCookie(t *testing.T) {
	tokens, err := matrixclient.NewSyncTokens([]byte(strings.Repeat("x", 32)))
	require.NoError(t, err)
	h := matrixDeviceManagement{
		tokens: tokens, account: "https://matrix.test" + matrixDeviceManagementPath,
		deps: Deps{OIDCProvider: &app.OIDCProvider{KratosLoginURL: "https://matrix.test/kratos/self-service/login/browser"}},
	}
	start := time.Now().Truncate(time.Second).Add(500 * time.Millisecond)
	intent := matrixclient.DeviceRemovalIntent{Actor: uuid.New(), Subject: uuid.New(), DeviceID: "<DEVICE>", IssuedAt: start}
	session, err := tokens.SealDeviceRemoval(intent)
	require.NoError(t, err)
	opened, err := tokens.OpenDeviceRemoval(session)
	require.NoError(t, err)
	require.True(t, start.Equal(opened.IssuedAt))
	in := deviceRequest{session: session, intent: opened}
	get := httptest.NewRequest(http.MethodGet, matrixDeviceManagementPath, nil)
	post := httptest.NewRequest(http.MethodPost, matrixDeviceManagementPath, nil)
	prior := start.Add(-100 * time.Millisecond)
	fresh := start.Add(100 * time.Millisecond)

	response := httptest.NewRecorder()
	h.finish(response, get, in, prior, "older")
	require.Equal(t, http.StatusFound, response.Code)
	require.Contains(t, response.Header().Get("Location"), "refresh=true")

	response = httptest.NewRecorder()
	h.finish(response, get, in, fresh, "new")
	require.Equal(t, http.StatusOK, response.Code)
	in.proof = tokens.DeviceConfirmation(session, "new")
	require.Contains(t, response.Body.String(), in.proof)
	require.Contains(t, response.Body.String(), "&lt;DEVICE&gt;")

	response = httptest.NewRecorder()
	h.finish(response, post, in, prior, "new")
	require.Equal(t, http.StatusForbidden, response.Code)
	response = httptest.NewRecorder()
	h.finish(response, post, in, fresh, "another")
	require.Equal(t, http.StatusForbidden, response.Code)
}
