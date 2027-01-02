package http

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

// ── stub OP: a minimal Hydra stand-in minting REAL RS256 tokens ──────────────

type stubOP struct {
	srv        *httptest.Server
	key        *rsa.PrivateKey
	clientID   string
	sub        uuid.UUID
	actorID    uuid.UUID
	authClaims jwt.MapClaims

	mu            sync.Mutex
	accessSerial  int
	refreshFail   string // non-empty ⇒ /token refresh grant answers this OAuth error
	omitIDToken   bool
	minted        []string
	revoked       []url.Values // RFC 7009 requests received at /oauth2/revoke
	revokeStatus  int          // 0 ⇒ 200
	noRevocation  bool         // discovery omits revocation_endpoint
	stallEndpoint string
	stallStarted  chan struct{}
	stallRelease  chan struct{}
}

func newStubOP(t *testing.T) *stubOP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	op := &stubOP{key: key, clientID: "alkemio-web-go", sub: uuid.New(), actorID: uuid.New()}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		if op.stall("discovery", r) {
			return
		}
		discovery := map[string]any{
			"issuer":                 op.srv.URL,
			"authorization_endpoint": op.srv.URL + "/oauth2/auth",
			"token_endpoint":         op.srv.URL + "/oauth2/token",
			"jwks_uri":               op.srv.URL + "/jwks",
			"end_session_endpoint":   op.srv.URL + "/oauth2/sessions/logout",
			"revocation_endpoint":    op.srv.URL + "/oauth2/revoke",
		}
		op.mu.Lock()
		if op.noRevocation {
			delete(discovery, "revocation_endpoint")
		}
		op.mu.Unlock()
		_ = json.NewEncoder(w).Encode(discovery)
	})
	mux.HandleFunc("/oauth2/revoke", func(w http.ResponseWriter, r *http.Request) {
		if op.stall("revoke", r) {
			return
		}
		_ = r.ParseForm()
		op.mu.Lock()
		defer op.mu.Unlock()
		op.revoked = append(op.revoked, r.PostForm)
		if op.revokeStatus != 0 {
			w.WriteHeader(op.revokeStatus)
		}
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		pub := &op.key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "stub",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/oauth2/token", op.token)
	op.srv = httptest.NewServer(mux)
	t.Cleanup(op.srv.Close)
	return op
}

// token handles both grants. The authorization code IS the nonce (the test
// crafts it that way) so the minted id_token carries the right nonce claim.
func (op *stubOP) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.Form.Get("grant_type") == "refresh_token" && op.stall("refresh", r) {
		return
	}
	if r.Form.Get("grant_type") != "refresh_token" && op.stall("exchange", r) {
		return
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if r.Form.Get("grant_type") == "refresh_token" && op.refreshFail != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": op.refreshFail})
		return
	}
	op.accessSerial++
	access := fmt.Sprintf("stub-access-token-%d-SECRET", op.accessSerial)
	refresh := fmt.Sprintf("stub-refresh-token-%d-SECRET", op.accessSerial)
	op.minted = append(op.minted, access, refresh)

	claims := jwt.MapClaims{
		"iss": op.srv.URL, "aud": op.clientID, "sub": op.sub.String(),
		"iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix(),
		"alkemio_actor_id": op.actorID.String(),
	}
	for key, value := range op.authClaims {
		claims[key] = value
	}
	if nonce := r.Form.Get("code"); nonce != "" {
		claims["nonce"] = nonce
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "stub"
	idToken, err := tok.SignedString(op.key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	response := map[string]any{
		"access_token": access, "token_type": "bearer", "expires_in": 600,
		"refresh_token": refresh, "id_token": idToken,
	}
	if op.omitIDToken {
		delete(response, "id_token")
	}
	_ = json.NewEncoder(w).Encode(response)
}

func (op *stubOP) stall(endpoint string, r *http.Request) bool {
	op.mu.Lock()
	stalled := op.stallEndpoint == endpoint
	started := op.stallStarted
	release := op.stallRelease
	op.mu.Unlock()
	if !stalled {
		return false
	}
	select {
	case started <- struct{}{}:
	case <-r.Context().Done():
		return true
	}
	select {
	case <-release:
	case <-r.Context().Done():
	}
	return true
}

// ── in-memory session store (Redis semantics covered by adapter/redis test) ──

type memStore struct {
	mu           sync.Mutex
	m            map[string]*session.Session
	t            map[string]string // tombstones
	beforeUpdate func(sid string)  // test hook: runs just before Update takes the store, to land a Destroy in that gap
	failUpdate   error             // test hook: Update fails as an unreachable store would
}

func newMemStore() *memStore {
	return &memStore{m: map[string]*session.Session{}, t: map[string]string{}}
}

func (s *memStore) Create(_ context.Context, sess *session.Session) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sid := uuid.NewString()
	s.m[sid] = storedMemorySession(sess)
	return sid, nil
}

func storedMemorySession(sess *session.Session) *session.Session {
	clone := *sess
	clone.ValidUntil = time.Now().Add(time.Hour)
	if absolute := time.Unix(sess.AbsoluteExpiresAt, 0); absolute.Before(clone.ValidUntil) {
		clone.ValidUntil = absolute
	}
	return &clone
}

func (s *memStore) Get(_ context.Context, sid string) (*session.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason, ok := s.t[sid]; ok {
		return nil, &session.TerminatedError{Reason: reason, At: time.Now().Unix()}
	}
	if sess, ok := s.m[sid]; ok {
		cp := *sess
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}

// Update has the Redis store's contract: it replaces a live session only and never creates one.
func (s *memStore) Update(_ context.Context, sid string, sess *session.Session) error {
	return s.update(sid, func(current *session.Session) {
		activityAt := max(current.LastExtendedAt, sess.LastExtendedAt)
		*current = *sess
		current.LastExtendedAt = activityAt
	})
}

func (s *memStore) Renew(_ context.Context, sid string, activityAt int64) error {
	return s.update(sid, func(current *session.Session) {
		current.LastExtendedAt = max(current.LastExtendedAt, activityAt)
	})
}

func (s *memStore) update(sid string, change func(*session.Session)) error {
	if s.beforeUpdate != nil {
		s.beforeUpdate(sid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failUpdate != nil {
		return s.failUpdate
	}
	if reason, ok := s.t[sid]; ok {
		return &session.TerminatedError{Reason: reason, At: time.Now().Unix()}
	}
	sess, ok := s.m[sid]
	if !ok {
		return domain.ErrNotFound
	}
	change(sess)
	s.m[sid] = storedMemorySession(sess)
	return nil
}

func (s *memStore) Destroy(_ context.Context, sid string, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sid)
	s.t[sid] = reason
	return nil
}

// ── harness ──────────────────────────────────────────────────────────────────

type bffHarness struct {
	waysDown  *atomic.Bool
	t         *testing.T
	op        *stubOP
	srv       *httptest.Server
	client    *http.Client
	store     *memStore
	sc        *middleware.SessionConfig
	responses []recordedResponse
}

type recordedResponse struct {
	path    string
	status  int
	body    string
	headers http.Header
}

func key32() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newBFFHarness(t *testing.T) *bffHarness {
	t.Helper()
	return newBFFHarnessLogging(t, zap.NewNop())
}

func newBFFHarnessLogging(t *testing.T, logger *zap.Logger) *bffHarness {
	t.Helper()
	return newBFFHarnessWithOIDCTimeout(t, logger, time.Second)
}

func newBFFHarnessWithOIDCTimeout(t *testing.T, logger *zap.Logger, oidcTimeout time.Duration) *bffHarness {
	t.Helper()
	const clientID = "alkemio-web-go"
	op := newStubOP(t)

	r := chi.NewRouter()
	store := newMemStore()
	sc := &middleware.SessionConfig{
		Store:        store,
		CookieName:   "alkemio_session",
		CookieSecure: false,
		Key:          mustDecode(key32()),
		IdleTTL:      14 * 24 * time.Hour,
	}
	waysDown := new(atomic.Bool)
	deps := Deps{
		SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		SecondFactorWays: func(_ context.Context, id uuid.UUID) (int, error) {
			if waysDown.Load() {
				return 0, context.DeadlineExceeded
			}
			if id != op.sub {
				return 0, domain.ErrNotFound
			}
			return 0, nil
		},
		Session:     sc,
		OIDC:        config.OIDC{IssuerURL: op.srv.URL, ClientID: clientID, RedirectURI: "http://localhost:3000/api/auth/oidc/callback", RefreshLeewayS: 30, HTTPTimeout: oidcTimeout},
		PreAuthKey:  key32(),
		AbsoluteTTL: 30 * 24 * time.Hour,
		Logger:      logger,
	}
	if err := Routes(context.Background(), r, deps); err != nil {
		t.Fatalf("routes: %v", err)
	}
	return &bffHarness{waysDown: waysDown, t: t, op: op, srv: newServerForRouter(t, r), client: newBFFClient(), store: store, sc: sc}
}

func newServerForRouter(t *testing.T, r chi.Router) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func newBFFClient() *http.Client {
	return &http.Client{
		Jar:           newCookieJar(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func TestOIDCEndSessionRoutes(t *testing.T) {
	h := newBFFHarness(t)
	for _, path := range []string{"/oidc/end_session", "/v1/oidc/end_session"} {
		t.Run(path, func(t *testing.T) {
			missing := h.get(path + "?id_token_hint=+")
			require.Equal(t, http.StatusBadRequest, missing.status)
			require.Contains(t, missing.body, "missing_id_token_hint")
			require.Empty(t, missing.header.Get("Location"))

			params := url.Values{"id_token_hint": {"token"}, "post_logout_redirect_uri": {"https://rp.example/logout?a=1"}, "state": {"opaque & state"}}
			r := h.get(path + "?" + params.Encode())
			require.Equal(t, http.StatusFound, r.status)
			location, err := url.Parse(r.header.Get("Location"))
			require.NoError(t, err)
			require.Equal(t, h.op.srv.URL+"/oauth2/sessions/logout", location.Scheme+"://"+location.Host+location.Path)
			require.Equal(t, params, location.Query())

			r = h.get(path + "?id_token_hint=+token+&redirect_to=https://other.example")
			require.Equal(t, h.op.srv.URL+"/oauth2/sessions/logout?id_token_hint=token", r.header.Get("Location"))
		})
	}
}

func TestOIDCRedirectGuard(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/oidc/login", nil)
	for _, target := range []string{" ", "javascript:alert(1)", "//other.example", "///other.example", "/\\other.example", "https:other.example", "https://[bad"} {
		w := httptest.NewRecorder()
		redirectOIDC(w, r, target)
		require.Equal(t, http.StatusBadGateway, w.Code, target)
		require.Empty(t, w.Header().Get("Location"))
	}
	for _, target := range []string{"/relative", "https://hydra.example/login"} {
		w := httptest.NewRecorder()
		redirectOIDC(w, r, " "+target+" ")
		require.Equal(t, http.StatusFound, w.Code)
		require.Equal(t, target, w.Header().Get("Location"))
	}
	require.NotNil(t, oidcRedirectTarget("https://hydra.example/logout", "HYDRA.example"))
	require.Nil(t, oidcRedirectTarget("https://other.example/logout", "hydra.example"))
	require.Nil(t, oidcRedirectTarget("/logout", "hydra.example"))
}

func mustDecode(hexKey string) []byte {
	b, _ := hex.DecodeString(hexKey)
	return b
}

// newCookieJar is a minimal jar (net/http/cookiejar needs a PSL list import;
// the test needs exact-host semantics only).
type cookieJar struct {
	mu sync.Mutex
	m  map[string]*http.Cookie
}

func newCookieJar() *cookieJar { return &cookieJar{m: map[string]*http.Cookie{}} }

func (j *cookieJar) SetCookies(_ *url.URL, cookies []*http.Cookie) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cookies {
		if c.MaxAge < 0 || c.Value == "" {
			delete(j.m, c.Name)
			continue
		}
		j.m[c.Name] = c
	}
}

func (j *cookieJar) Cookies(u *url.URL) []*http.Cookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]*http.Cookie, 0, len(j.m))
	for _, c := range j.m {
		if c.Path == "" || strings.HasPrefix(u.Path, c.Path) {
			out = append(out, c)
		}
	}
	return out
}

// httpResult is a fully-consumed response (body read + closed in get).
type httpResult struct {
	status int
	header http.Header
	body   string
}

func (h *bffHarness) get(path string) httpResult {
	h.t.Helper()
	resp, err := h.client.Get(h.srv.URL + path)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	res := httpResult{status: resp.StatusCode, header: resp.Header, body: string(body)}
	h.responses = append(h.responses, recordedResponse{
		path: path, status: res.status, body: res.body, headers: res.header,
	})
	return res
}

func (h *bffHarness) getWithContext(ctx context.Context, path string) httpResult {
	h.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.srv.URL+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, cookie := range h.client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	res := httpResult{status: rec.Code, header: rec.Header(), body: rec.Body.String()}
	h.responses = append(h.responses, recordedResponse{path: path, status: res.status, body: res.body, headers: res.header})
	return res
}

// login walks §1+§2: /login → extract state/nonce from the authorize
// redirect → /callback with code := nonce (the stub mints accordingly).
func (h *bffHarness) login(returnTo string) httpResult {
	h.t.Helper()
	res := h.get("/api/auth/oidc/login?returnTo=" + url.QueryEscape(returnTo))
	if res.status != http.StatusFound {
		h.t.Fatalf("login: status %d", res.status)
	}
	loc, err := url.Parse(res.header.Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), h.op.srv.URL) {
		h.t.Fatalf("login redirect %q not at stub OP", res.header.Get("Location"))
	}
	q := loc.Query()
	for _, p := range []string{"code_challenge", "nonce", "state", "audience", "prompt"} {
		if q.Get(p) == "" {
			h.t.Fatalf("authorize URL missing %s: %s", p, loc)
		}
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("prompt") != "login" || q.Get("audience") != "alkemio-web" {
		h.t.Fatalf("authorize URL params off-contract: %s", loc)
	}
	return h.get("/api/auth/oidc/callback?state=" + url.QueryEscape(q.Get("state")) +
		"&code=" + url.QueryEscape(q.Get("nonce")))
}

// A logout that lands between a refresh's read and its write stays a logout: the rotation's Update must not bring the
// session back, and the refresh answers as a torn-down session (401, cookie cleared), not as an outage.
func TestRefreshRotationCannotResurrectASessionDestroyedMidFlight(t *testing.T) {
	h := newBFFHarness(t)
	h.login("/")
	h.store.beforeUpdate = func(sid string) { _ = h.store.Destroy(context.Background(), sid, "logout") }

	res := h.get("/api/auth/oidc/refresh")
	if res.status != http.StatusUnauthorized || !strings.Contains(res.body, "session_terminated") {
		t.Fatalf("refresh over a concurrent logout: %d %s", res.status, res.body)
	}
	if cleared := res.header.Get("Set-Cookie"); !strings.Contains(cleared, "alkemio_session=") || !strings.Contains(cleared, "Max-Age=0") {
		t.Fatalf("the cookie must be cleared: %q", cleared)
	}
	h.store.beforeUpdate = nil
	if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusUnauthorized {
		t.Fatalf("probe after the raced logout: %d", res.status)
	}
	for sid := range h.store.t {
		var term *session.TerminatedError
		if _, err := h.store.Get(context.Background(), sid); !errors.As(err, &term) || term.Reason != "logout" {
			t.Fatalf("the destroyed session must stay destroyed: %v", err)
		}
	}
}

// A session that expires between a refresh's read and its write is gone, not an outage: 401 no_session, cookie cleared,
// and nothing is created in its place.
func TestRefreshRotationOverAnExpiredSessionIsUnauthenticated(t *testing.T) {
	h := newBFFHarness(t)
	h.login("/")
	h.store.beforeUpdate = func(sid string) {
		h.store.mu.Lock()
		defer h.store.mu.Unlock()
		delete(h.store.m, sid)
	}

	res := h.get("/api/auth/oidc/refresh")
	if res.status != http.StatusUnauthorized || !strings.Contains(res.body, "no_session") {
		t.Fatalf("refresh over an expired session: %d %s", res.status, res.body)
	}
	if !strings.Contains(res.header.Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("the cookie must be cleared: %q", res.header.Get("Set-Cookie"))
	}
	if len(h.store.m) != 0 {
		t.Fatalf("the failed write created a session: %d", len(h.store.m))
	}
}

// ── the contract walk ────────────────────────────────────────────────────────

//nolint:gocyclo // one linear contract walk
func TestBFFLifecycleAndTokenConfinement(t *testing.T) {
	h := newBFFHarness(t)

	// Probe without a session: 401 (§4).
	if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusUnauthorized {
		t.Fatalf("probe without session: %d", res.status)
	}

	// Login + callback: session cookie + redirect to returnTo (§1/§2).
	cb := h.login("/welcome")
	if cb.status != http.StatusFound || cb.header.Get("Location") != "/welcome" {
		t.Fatalf("callback: %d → %q", cb.status, cb.header.Get("Location"))
	}

	// A live session probe returns the token and the current refusal flag (§4).
	probe := h.get("/api/auth/oidc/id-token-hint")
	if probe.status != http.StatusOK || probe.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("probe: %d %q", probe.status, probe.header.Get("Cache-Control"))
	}
	var hint struct {
		IDToken  string `json:"id_token"`
		Required *bool  `json:"second_factor_required"`
	}
	require.NoError(t, json.Unmarshal([]byte(probe.body), &hint))
	require.NotEmpty(t, hint.IDToken)
	require.NotNil(t, hint.Required)
	require.False(t, *hint.Required)

	// Refresh: 204, then 204 again via the 30 s dedup (§3).
	if res := h.get("/api/auth/oidc/refresh"); res.status != http.StatusNoContent {
		t.Fatalf("refresh: %d", res.status)
	}
	serialAfterFirst := h.op.accessSerial
	if res := h.get("/api/auth/oidc/refresh"); res.status != http.StatusNoContent {
		t.Fatalf("deduped refresh: %d", res.status)
	}
	if h.op.accessSerial != serialAfterFirst {
		t.Fatal("dedup window must not hit the OP again")
	}

	// Logout: 302 through end-session, then the probe 401s.
	logout := h.get("/api/auth/oidc/logout")
	if logout.status != http.StatusFound ||
		!strings.HasPrefix(logout.header.Get("Location"), h.op.srv.URL+"/oauth2/sessions/logout") {
		t.Fatalf("logout: %d → %q", logout.status, logout.header.Get("Location"))
	}
	if !strings.Contains(logout.header.Get("Location"), "post_logout_redirect_uri=") {
		t.Fatal("logout redirect missing post_logout_redirect_uri")
	}
	if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusUnauthorized {
		t.Fatalf("probe after logout: %d", res.status)
	}

	// Logout with no cookie at all: 204 (§5).
	if res := h.get("/api/auth/oidc/logout"); res.status != http.StatusNoContent {
		t.Fatalf("logout without cookie: %d", res.status)
	}

	// Callback with provider error param: the sign-in landing (§2).
	if res := h.get("/api/auth/oidc/callback?error=access_denied"); res.status != http.StatusFound ||
		res.header.Get("Location") != "/login?app_signin=failed" || strings.Contains(res.body, "Authentication failed") {
		t.Fatalf("error callback: %d %q %q", res.status, res.header.Get("Location"), res.body)
	}

	// Terminal refresh failure: fresh session, OP revokes → 401
	// session_terminated, session torn down (§3).
	h.login("/")
	h.op.mu.Lock()
	h.op.refreshFail = "invalid_grant"
	h.op.mu.Unlock()
	term := h.get("/api/auth/oidc/refresh")
	if term.status != http.StatusUnauthorized || !strings.Contains(term.body, "session_terminated") {
		t.Fatalf("terminal refresh: %d %s", term.status, term.body)
	}
	if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusUnauthorized {
		t.Fatalf("probe after termination: %d", res.status)
	}

	// No access/refresh token EVER appears in any response body or
	// non-cookie header. The stub marks all minted token values.
	h.op.mu.Lock()
	minted := append([]string(nil), h.op.minted...)
	h.op.mu.Unlock()
	if len(minted) < 4 {
		t.Fatalf("stub minted only %d tokens — walk incomplete", len(minted))
	}
	for _, rec := range h.responses {
		for _, secret := range minted {
			if strings.Contains(rec.body, secret) {
				t.Fatalf("VIOLATION: token in body of %s", rec.path)
			}
			for name, vals := range rec.headers {
				if name == "Set-Cookie" {
					continue // the session cookie carries only the signed sid
				}
				for _, v := range vals {
					if strings.Contains(v, secret) {
						t.Fatalf("VIOLATION: token in header %s of %s", name, rec.path)
					}
				}
			}
		}
		// And the cookie itself never carries token material either.
		for _, v := range rec.headers.Values("Set-Cookie") {
			for _, secret := range minted {
				if strings.Contains(v, secret) {
					t.Fatalf("VIOLATION: token in Set-Cookie of %s", rec.path)
				}
			}
		}
	}
}

func zeroSecondFactorWays(context.Context, uuid.UUID) (int, error) { return 0, nil }

func TestBFFPreAuthCookieLivesThirtyMinutes(t *testing.T) {
	login := newBFFHarness(t).get("/api/auth/oidc/login?returnTo=%2F")
	require.Equal(t, http.StatusFound, login.status)
	for _, cookie := range (&http.Response{Header: login.header}).Cookies() {
		if cookie.Name != preAuthCookieName {
			continue
		}
		require.Equal(t, 1800, cookie.MaxAge)
		var claims jwt.RegisteredClaims
		_, _, err := jwt.NewParser().ParseUnverified(cookie.Value, &claims)
		require.NoError(t, err)
		require.Equal(t, 1800*time.Second, claims.ExpiresAt.Sub(claims.IssuedAt.Time))
		return
	}
	t.Fatal("pre-auth cookie missing")
}

func TestBFFCopiesOriginalAssuranceAndKeepsTheCookieWhenWayCountFails(t *testing.T) {
	h := newBFFHarness(t)
	h.op.authClaims = jwt.MapClaims{"acr": "aal2"}
	require.Equal(t, http.StatusFound, h.login("/spaces").status)
	address, err := url.Parse(h.srv.URL + "/")
	require.NoError(t, err)
	cookies := h.client.Jar.Cookies(address)
	require.Len(t, cookies, 1)
	id, ok := middleware.VerifySessionCookie(cookies[0].Value, h.sc.Key)
	require.True(t, ok)
	record, err := h.store.Get(t.Context(), id)
	require.NoError(t, err)
	require.True(t, record.AAL2)
	require.NotNil(t, record.SecondFactorWays, "a counted zero is different from an older session without a count")
	require.Zero(t, *record.SecondFactorWays)

	h.waysDown.Store(true)
	h.op.mu.Lock()
	h.op.authClaims = jwt.MapClaims{"acr": "aal1"}
	h.op.mu.Unlock()
	require.Equal(t, http.StatusNoContent, h.get("/api/auth/oidc/refresh").status, "refresh preserves the original proof and takes no ways read")
	record, err = h.store.Get(t.Context(), id)
	require.NoError(t, err)
	require.True(t, record.AAL2)
	require.NotNil(t, record.SecondFactorWays)
	require.Zero(t, *record.SecondFactorWays)
	failed := h.login("/spaces")
	require.Equal(t, http.StatusServiceUnavailable, failed.status)
	require.NotEmpty(t, failed.header.Get("Retry-After"))
	require.Equal(t, cookies[0].Value, h.client.Jar.Cookies(address)[0].Value)
	require.Equal(t, http.StatusOK, h.get("/api/auth/oidc/id-token-hint").status)
}

func noSecondFactorRequirement(context.Context, app.ActorContext, bool) (app.SecondFactorRequirement, error) {
	return app.SecondFactorRequirement{}, nil
}

func noSyncWake(context.Context, uuid.UUID) error { return nil }
