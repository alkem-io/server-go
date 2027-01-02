package http

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

// fakeHydra is Hydra's admin API with the v26.2.0 shapes the same-Hydra probe measured: 409 for any repeat
// create (identical or not), registration_access_token in the create response, 410 for a handled challenge.
type fakeHydra struct {
	mu        sync.Mutex
	srv       *httptest.Server
	logins    map[string]app.HydraLoginRequest
	consents  map[string]any
	accepted  map[string]map[string]any
	rejected  map[string]app.HydraReject
	refused   map[string]string // a challenge answered 401 with this body on get, accept and reject
	clients   map[string]map[string]any
	creates   int
	loseReply bool                      // the next create succeeds but its reply is lost (500)
	precreate bool                      // another replica creates the client between our read and our create (409)
	tokens    map[string]map[string]any // introspection documents by token
	lostAfter bool                      // introspection becomes unavailable right after a consent-session delete
	lost      bool
	deleted   []string               // consent_request_id parameters of every consent-session delete, as sent
	sessions  map[uuid.UUID][]string // consent sessions by subject: consent request ids (32-hex), paged by 2
	families  map[string][]string    // a consent request id's tokens, ended with it
	stuck     bool                   // a consent-session delete is accepted and removes nothing
	deleteErr bool                   // consent-session deletes answer 503
	listErr   bool                   // consent-session lists answer 503
	badLink   bool                   // the list's next link points outside the admin API
	linkStyle string                 // how the list writes its next link (RFC 8288 forms, malformed, a loop)
	discovery map[string]any         // the issuer's published metadata; nil = unavailable

	loseConsentReply  bool
	beforeLoginAccept func(context.Context)
}

// family records one grant family as Hydra stores it: the subject's consent session and the tokens it issued.
func (f *fakeHydra) family(subject, consentRequestID uuid.UUID, tokens ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := hex.EncodeToString(consentRequestID[:])
	f.sessions[subject] = append(f.sessions[subject], id)
	f.families[id] = tokens
}

func (f *fakeHydra) listed(subject, consentRequestID uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.sessions[subject], hex.EncodeToString(consentRequestID[:]))
}

// fakeClientID is the client's own id, or one generated as Hydra does for a client created without one.
func fakeClientID(c map[string]any) string {
	id, _ := c["client_id"].(string)
	if id == "" {
		id = uuid.NewString()
		c["client_id"] = id
	}
	return id
}

func newFakeHydra(t *testing.T) *fakeHydra {
	f := &fakeHydra{logins: map[string]app.HydraLoginRequest{}, consents: map[string]any{},
		accepted: map[string]map[string]any{}, rejected: map[string]app.HydraReject{}, refused: map[string]string{}, clients: map[string]map[string]any{}}
	mux := http.NewServeMux()
	req := func(flow string, get func(string) (any, bool)) {
		mux.HandleFunc("GET /admin/oauth2/auth/requests/"+flow, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			v, ok := get(r.URL.Query().Get(flow + "_challenge"))
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(v)
		})
		for _, action := range []string{"accept", "reject"} {
			mux.HandleFunc("PUT /admin/oauth2/auth/requests/"+flow+"/"+action, func(w http.ResponseWriter, r *http.Request) {
				f.mu.Lock()
				defer f.mu.Unlock()
				ch := r.URL.Query().Get(flow + "_challenge")
				if _, ok := f.accepted[ch]; ok {
					w.WriteHeader(http.StatusGone)
					return
				}
				body := map[string]any{}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if action == "accept" {
					if !f.accept(r.Context(), flow, ch, body) {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				} else {
					f.rejected[ch] = app.HydraReject{Error: fmt.Sprint(body["error"]), Description: fmt.Sprint(body["error_description"])}
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"redirect_to": "https://hydra.test/" + flow + "/" + action + "?" + ch})
			})
		}
	}
	req("login", func(c string) (any, bool) { v, ok := f.logins[c]; return v, ok })
	req("consent", func(c string) (any, bool) { v, ok := f.consents[c]; return v, ok })
	req("logout", func(c string) (any, bool) { return map[string]string{"subject": "s"}, c != "" })
	mux.HandleFunc("GET /admin/clients/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		c, ok := f.clients[r.PathValue("id")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(c)
	})
	mux.HandleFunc("POST /admin/clients", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		c := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&c)
		id := fakeClientID(c)
		delete(c, "client_secret") // Hydra never returns the secret on read
		for k, v := range c {
			if d, err := time.ParseDuration(fmt.Sprint(v)); strings.HasSuffix(k, "_lifespan") && err == nil {
				c[k] = d.String() // Hydra reads lifespans back normalised
			}
		}
		if f.precreate {
			f.precreate = false
			f.clients[id] = c
			f.creates++
		}
		if _, ok := f.clients[id]; ok {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.clients[id] = c
		f.creates++
		if f.loseReply {
			f.loseReply = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		out := map[string]any{"registration_access_token": "ory_at_secret", "registration_client_uri": "https://hydra.test/oauth2/register/" + id}
		for k, v := range c {
			out[k] = v
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(out)
	})
	f.serveTokens(mux)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.discovery == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(f.discovery)
	})
	f.srv = httptest.NewServer(f.refusing(mux))
	t.Cleanup(f.srv.Close)
	return f
}

// refusing answers a refused challenge before the admin API sees it.
func (f *fakeHydra) refusing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		body, ok := f.refused[q.Get("login_challenge")+q.Get("consent_challenge")+q.Get("logout_challenge")]
		f.mu.Unlock()
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, body)
	})
}

func (f *fakeHydra) accept(ctx context.Context, flow, challenge string, body map[string]any) bool {
	if flow == "login" && f.beforeLoginAccept != nil {
		f.beforeLoginAccept(ctx)
	}
	f.accepted[challenge] = body
	if flow == "consent" && f.loseConsentReply {
		f.loseConsentReply = false
		return false
	}
	return true
}

// serveTokens is Hydra's admin introspection and public RFC 7009 revocation over an in-memory token table.
func (f *fakeHydra) serveTokens(mux *http.ServeMux) {
	f.tokens = map[string]map[string]any{}
	f.serveConsentSessions(mux)
	mux.HandleFunc("POST /admin/oauth2/introspect", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.lost {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		doc, ok := f.tokens[r.FormValue("token")]
		if active, _ := doc["active"].(bool); !ok || !active {
			doc = map[string]any{"active": false}
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
}

func (f *fakeHydra) serveConsentSessions(mux *http.ServeMux) {
	f.sessions, f.families = map[uuid.UUID][]string{}, map[string][]string{}
	// v26.2.0 (evidence 6f2d1776): the id ALONE (any other parameter is a 400), unscoped, 204 also for unknown ids;
	// only the 32-hex form matches.
	mux.HandleFunc("DELETE /admin/oauth2/auth/sessions/consent", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		q := r.URL.Query()
		switch {
		case f.deleteErr:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case len(q) != 1 || q.Get("consent_request_id") == "":
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := q.Get("consent_request_id")
		f.deleted, f.lost = append(f.deleted, id), f.lostAfter
		if !f.stuck {
			for subject, ids := range f.sessions {
				f.sessions[subject] = slices.DeleteFunc(ids, func(x string) bool { return x == id })
			}
			for _, token := range f.families[id] {
				if doc, ok := f.tokens[token]; ok {
					doc["active"] = false
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /admin/oauth2/auth/sessions/consent", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.listErr {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		subject, _ := uuid.Parse(r.URL.Query().Get("subject"))
		ids := f.sessions[subject]
		start, _ := strconv.Atoi(r.URL.Query().Get("page_token"))
		end := min(start+2, len(ids))
		page := func(n int) string {
			return fmt.Sprintf("/admin/oauth2/auth/sessions/consent?page_size=2&page_token=%d&subject=%s", n, subject)
		}
		w.Header().Set("Link", "<"+page(0)+`>; rel="first"`)
		if end < len(ids) {
			next := page(end)
			if f.badLink {
				next = "http://elsewhere.test" + next
			}
			if f.linkStyle == "loop" {
				next = page(start)
			}
			w.Header().Add("Link", fmt.Sprintf(map[string]string{
				"":          `<%s>; rel="next"`,
				"loop":      `<%s>; rel="next"`,
				"params":    `<%s>; rel="next"; title="more, and \"quoted\""`,
				"unquoted":  `<%s>; rel=next`,
				"multi":     `<%s>; REL="last NEXT"`,
				"malformed": `%s>; rel="next"`,
			}[f.linkStyle], next))
		}
		out := []map[string]any{}
		for _, id := range ids[start:end] {
			out = append(out, map[string]any{"consent_request": map[string]any{"consent_request_id": id}})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
}

// fakeKratos serves the admin identity lookup and the public whoami for the ory_kratos_session cookie; a pending
// identity's address is not verified yet.
type fakeKratos struct {
	srv       *httptest.Server
	sessions  map[string]uuid.UUID // cookie value → identity
	assurance string
	email     map[uuid.UUID]string
	pending   map[uuid.UUID]bool
	fail      int    // non-zero: every endpoint answers this status, with raw as its body
	raw       string // non-empty: every endpoint answers with this body (200 unless fail is set)
}

func newFakeKratos(t *testing.T) *fakeKratos {
	k := &fakeKratos{sessions: map[string]uuid.UUID{}, email: map[uuid.UUID]string{}, pending: map[uuid.UUID]bool{}}
	identityJSON := func(id uuid.UUID) map[string]any {
		return map[string]any{"id": id, "state": "active", "updated_at": time.Now().UTC(), "traits": map[string]any{"email": k.email[id], "name": map[string]string{"first": "Ada", "last": "Lovelace"}, "accepted_terms": false},
			"verifiable_addresses": []map[string]any{{"value": k.email[id], "verified": !k.pending[id]}}}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sessions/whoami", func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("ory_kratos_session")
		id, ok := k.sessions[func() string {
			if err != nil {
				return ""
			}
			return c.Value
		}()]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "identity": identityJSON(id), "authenticator_assurance_level": k.assurance,
			"authentication_methods": []map[string]string{{"method": "password"}}})
	})
	mux.HandleFunc("GET /admin/identities/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := uuid.Parse(r.PathValue("id"))
		if _, ok := k.email[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(identityJSON(id))
	})
	k.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case k.fail != 0:
			w.WriteHeader(k.fail)
			_, _ = io.WriteString(w, k.raw)
		case k.raw != "":
			_, _ = io.WriteString(w, k.raw)
		default:
			mux.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(k.srv.Close)
	return k
}

const (
	apiScope   = "urn:matrix:client:api:*"
	devPrefix  = "urn:matrix:client:device:"
	matrixAud  = "urn:alkemio:matrix"
	policyMeta = "alkemio_client_policy"
)

var oidcPlaceholders = map[string]string{"public_origin": "http://core.test", "synapse_public_url": "http://synapse.test",
	"synapse_client_secret": "s3cret", "element_web_origin": "http://element.test"}

type oidcHarness struct {
	identity  *app.LinkedIdentityService
	coreActor uuid.UUID
	t         *testing.T
	hydra     *fakeHydra
	kratos    *fakeKratos
	svc       *app.OIDCProvider
	pool      *pgxpool.Pool
	store     *postgres.Store
	lookups   *postgres.IdentityLookups
	srv       *httptest.Server
	client    *http.Client
}

func newOIDCHarness(t *testing.T) *oidcHarness {
	t.Helper()
	traced := testkit.RegistryDatabase(t).Config()
	traced.ConnConfig.Tracer = postgres.SQLTracer{} // counts statements only for a context carrying app.SQLStats
	pool, err := pgxpool.NewWithConfig(context.Background(), traced)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistry(context.Background(), pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(context.Background(), t, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())))
	require.NoError(t, err)
	store.SetRegistry(registry)
	fh, fk := newFakeHydra(t), newFakeKratos(t)
	kc := kratos.NewClient(fk.srv.URL, fk.srv.URL)
	coreActor, err := store.ServiceActor(context.Background(), "core")
	require.NoError(t, err)
	lookups := postgres.NewIdentityLookups(pgscope.NewIdentityQueries(pgscope.New(pool)), store)
	identitySvc := app.NewLinkedIdentityService(lookups)
	h := &oidcHarness{identity: identitySvc, coreActor: coreActor, t: t, hydra: fh, kratos: fk, pool: pool, store: store, lookups: lookups, client: newBFFClient()}
	logger := zaptest.NewLogger(t)
	svc := &app.OIDCProvider{Hydra: hydra.NewClient(fh.srv.URL, fh.srv.URL), Sessions: kc, Identities: kc, Identity: identitySvc, Admission: store, Clients: store.OIDCClients(oidcPlaceholders), Devices: store.DeviceGrants(),
		KratosLoginURL: "http://kratos.test/self-service/login/browser", LoginURL: "http://core.test/api/oidc/login", Logger: logger}
	op := newStubOP(t)
	r := chi.NewRouter()
	r.Use(middleware.NewClientIP(config.Proxy{}).Middleware) // as in production: the first middleware derives the client address
	require.NoError(t, Routes(context.Background(), r, Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		OIDC:   config.OIDC{IssuerURL: op.srv.URL, ClientID: "alkemio-web-go", RedirectURI: "http://core.test/api/auth/oidc/callback", HTTPTimeout: time.Second},
		Logger: logger, OIDCProvider: svc, PreAuthKey: key32(),
		Matrix:  config.Matrix{ServerName: "alkemio.example", PublicHomeserverURL: "https://alkemio.example", MaxRequestBytes: 65536},
		Session: &middleware.SessionConfig{Store: newMemStore(), CookieName: "alkemio_session", Key: mustDecode(key32()), IdleTTL: time.Hour},
	}))
	h.svc, h.srv = svc, newServerForRouter(t, r)
	return h
}

type oidcResult struct {
	status int
	header http.Header
	body   []byte
}

func (h *oidcHarness) do(method, path, cookie string, body any) oidcResult {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	target, err := url.ParseRequestURI(path)
	require.NoError(h.t, err)
	req, err := http.NewRequest(method, h.srv.URL, rd)
	require.NoError(h.t, err)
	req.URL.Path, req.URL.RawPath, req.URL.RawQuery = target.Path, target.RawPath, target.RawQuery
	if cookie != "" {
		req.Header.Set("Cookie", "ory_kratos_session="+cookie)
	}
	resp, err := h.client.Do(req)
	require.NoError(h.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return oidcResult{status: resp.StatusCode, header: resp.Header, body: raw}
}

func (h *oidcHarness) unboundUser(email string) (uuid.UUID, string) {
	id := uuid.New()
	h.kratos.email[id] = email
	cookie := "sess-" + id.String()
	h.kratos.sessions[cookie] = id
	return id, cookie
}

func (h *oidcHarness) bindUser(id uuid.UUID) {
	h.t.Helper()
	seed := &user.User{Email: h.kratos.email[id], FirstName: "Ada", LastName: "Lovelace", KratosIdentityID: &id}
	_, err := testkit.SeedUserGraph(h.t.Context(), h.pool, seed, "Ada Lovelace")
	require.NoError(h.t, err)
}

func (h *oidcHarness) user(email string) (uuid.UUID, string) {
	h.t.Helper()
	id, cookie := h.unboundUser(email)
	h.bindUser(id)
	return id, cookie
}

// Core serves Hydra's login/consent/logout and token hook and the registration broker from declared rows.
func TestIdentityRoutesRejectActorAssertedVerdicts(t *testing.T) {
	h := newOIDCHarness(t)
	for _, path := range []string{"/rest/internal/authz/check", "/rest/internal/authz/check-batch"} {
		response := h.do(http.MethodPost, path, "", map[string]any{"actorId": uuid.New(), "entityId": uuid.New(), "privilege": "READ"})
		require.Equal(t, http.StatusNotFound, response.status)
	}
}

func TestOIDCLoginAcceptsTheLiveSessionWithItsAuthenticationMethods(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	client := h.storedClient("alkemio-web-go")
	id, cookie := h.user("ada@example.test")
	h.hydra.logins["L1"] = app.HydraLoginRequest{Client: client}
	h.kratos.assurance = "aal2"

	res := h.do(http.MethodGet, "/api/oidc/login?login_challenge=L1", "", nil)
	require.Equal(t, http.StatusFound, res.status)
	loc, _ := url.Parse(res.header.Get("Location"))
	require.Equal(t, "http://kratos.test/self-service/login/browser", loc.Scheme+"://"+loc.Host+loc.Path)
	require.Equal(t, "http://core.test/api/oidc/login?login_challenge=L1", loc.Query().Get("return_to"))
	require.NotContains(t, h.hydra.accepted, "L1")

	res = h.do(http.MethodGet, "/api/oidc/login?login_challenge=L1", cookie, nil)
	require.Equal(t, "https://hydra.test/login/accept?L1", res.header.Get("Location"))
	require.Equal(t, id.String(), h.hydra.accepted["L1"]["subject"])
	require.Equal(t, []any{"password"}, h.hydra.accepted["L1"]["amr"])
	require.Equal(t, "aal2", h.hydra.accepted["L1"]["acr"])

	_, other := h.user("eve@example.test")
	h.hydra.logins["L2"] = app.HydraLoginRequest{Skip: true, Subject: &id, Client: client}
	h.do(http.MethodGet, "/api/oidc/login?login_challenge=L2", other, nil)
	require.Equal(t, "login_required", h.hydra.rejected["L2"].Error, "a remembered login needs the same live identity")
	h.hydra.logins["L3"] = app.HydraLoginRequest{Skip: true, Subject: &id, Client: client}
	h.do(http.MethodGet, "/api/oidc/login?login_challenge=L3", "", nil)
	require.Equal(t, "login_required", h.hydra.rejected["L3"].Error)

	res = h.do(http.MethodGet, "/api/oidc/login?login_challenge=unknown", cookie, nil)
	require.Equal(t, "/login?app_signin=failed", res.header.Get("Location"))
}

// kratosSecondStepOwed is the whoami answer of Kratos v26.2.0 for a session that passed only its first step.
const kratosSecondStepOwed = `{"error":{"id":"session_aal2_required","code":403,"status":"Forbidden","reason":"An active session was found but it does not fulfill the requested Authenticator Assurance Level. Please verify yourself with a second factor to resolve this issue.","details":{"redirect_browser_to":"http://kratos.test/self-service/login/browser?aal=aal2"},"message":"Session does not fulfill the requested Authenticator Assurance Level"},"redirect_browser_to":"http://kratos.test/self-service/login/browser?aal=aal2"}`

func TestOIDCLoginAsksForTheSecondStepWhenTheSessionOwesIt(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	client := h.storedClient("alkemio-web-go")
	id := uuid.New()
	h.hydra.logins["L1"] = app.HydraLoginRequest{Client: client}
	h.hydra.logins["L2"] = app.HydraLoginRequest{Skip: true, Subject: &id, Client: client}
	toKratos := func(cookie string) url.Values {
		t.Helper()
		res := h.do(http.MethodGet, "/api/oidc/login?login_challenge=L1", cookie, nil)
		require.Equal(t, http.StatusFound, res.status)
		loc, err := url.Parse(res.header.Get("Location"))
		require.NoError(t, err)
		require.Equal(t, "http://kratos.test/self-service/login/browser", loc.Scheme+"://"+loc.Host+loc.Path)
		return loc.Query()
	}
	back := "http://core.test/api/oidc/login?login_challenge=L1"
	require.Equal(t, url.Values{"return_to": {back}}, toKratos("stale"), "no live session: the plain login")
	h.kratos.fail = http.StatusForbidden
	for _, body := range []string{"", "<html>", `{"error":{"id":"security_csrf_violation","code":403,"status":"Forbidden"}}`} {
		h.kratos.raw = body
		require.Equal(t, url.Values{"return_to": {back}}, toKratos("owed"), "another 403 is no live session: %q", body)
	}
	h.kratos.raw = kratosSecondStepOwed
	require.Equal(t, url.Values{"return_to": {back}, "aal": {"aal2"}}, toKratos("owed"), "the login asks for the owed second step")
	h.do(http.MethodGet, "/api/oidc/login?login_challenge=L2", "owed", nil)
	require.Equal(t, "login_required", h.hydra.rejected["L2"].Error, "a remembered login is never redirected")
	require.NotContains(t, h.hydra.accepted, "L1")
}

// hydraExpiredChallenge is the admin API's answer of Hydra v26.2.0 for a login challenge older than
// ttl.login_consent_request (30 minutes by default), on get, accept and reject alike. For a consent challenge it says
// "consent request".
const hydraExpiredChallenge = `{"error":"request_unauthorized","error_description":"The request could not be authorized. The login request has expired, please try again."}`

func TestOIDCChallengeTheProviderNoLongerHasLandsOnTheSignInScreen(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	_, cookie := h.user("ada@example.test")
	answered := func(path string, status int, location, why string) {
		t.Helper()
		res := h.do(http.MethodGet, path, cookie, nil)
		require.Equal(t, status, res.status, "%s: %s", path, why)
		require.Equal(t, location, res.header.Get("Location"), "%s: %s", path, why)
	}
	const landing = "/login?app_signin=failed"
	h.hydra.refused["expired"] = hydraExpiredChallenge
	for _, path := range []string{
		"/api/oidc/login?login_challenge=expired", "/api/oidc/login?login_challenge=unknown",
		"/api/oidc/consent?consent_challenge=expired", "/api/oidc/consent?consent_challenge=unknown",
	} {
		answered(path, http.StatusFound, landing, "a new sign-in recovers a challenge the provider no longer has")
	}

	answered("/api/oidc/logout?logout_challenge=", http.StatusBadRequest, "", "an unknown logout challenge keeps its answer")
	answered("/api/oidc/logout?logout_challenge=used", http.StatusFound, "https://hydra.test/logout/accept?used", "the first use is accepted")
	answered("/api/oidc/logout?logout_challenge=used", http.StatusBadRequest, "", "a used logout challenge (410) keeps its answer")
	answered("/api/oidc/logout?logout_challenge=expired", http.StatusServiceUnavailable, "", "a logout challenge is never classified as expired")
	h.hydra.consents["malformed"] = map[string]any{"subject": "not-a-uuid", "client": h.storedClient("alkemio-web-go"), "requested_scope": []string{"openid"}}
	answered("/api/oidc/consent?consent_challenge=malformed", http.StatusBadRequest, "", "provider data that does not decode is not a gone challenge")

	for _, body := range []string{"", "<html>", `{"error":"unauthorized"}`, `{"error":{"code":401,"status":"Unauthorized"}}`} {
		h.hydra.refused["refused"] = body
		for _, path := range []string{"/api/oidc/login?login_challenge=refused", "/api/oidc/consent?consent_challenge=refused"} {
			answered(path, http.StatusServiceUnavailable, "", "another 401 is a provider failure: "+body)
		}
	}
}

func (h *oidcHarness) storedClient(id string) app.HydraClient {
	raw, _ := json.Marshal(h.hydra.clients[id])
	var c app.HydraClient
	_ = json.Unmarshal(raw, &c)
	return c
}

// confirmConsent drives the sign-in consent screen a registered client gets: the page, then the posted decision.
func (h *oidcHarness) confirmConsent(ch string, cr app.HydraConsentRequest, decision string) oidcResult {
	h.t.Helper()
	if cr.ConsentRequestID == uuid.Nil {
		cr.ConsentRequestID = uuid.New()
	}
	h.hydra.consents[ch] = cr
	page := h.do(http.MethodGet, "/api/oidc/consent?consent_challenge="+ch, "", nil)
	require.Equal(h.t, http.StatusOK, page.status, string(page.body))
	require.Contains(h.t, string(page.body), "Continue to "+cr.Client.ClientName+"?")
	require.Equal(h.t, "no-store", page.header.Get("Cache-Control"))
	require.Contains(h.t, page.header.Get("Content-Security-Policy"), "frame-ancestors 'none'")
	require.Contains(h.t, string(page.body), "Only continue if you started this sign-in and recognise this site.")
	require.NotContains(h.t, page.header.Get("Content-Security-Policy"), "form-action", "the sign-in must be able to end at the client's own redirect")
	require.NotContains(h.t, h.hydra.accepted, ch, "nothing is granted before the user decides")
	token := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(string(page.body))
	require.Len(h.t, token, 2)
	form := url.Values{"consent_challenge": {ch}, "csrf": {token[1]}, "decision": {decision}}
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+"/api/oidc/consent", strings.NewReader(form.Encode()))
	require.NoError(h.t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", signinConsentCookieName(token[1])+"="+token[1])
	resp, err := h.client.Do(req)
	require.NoError(h.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return oidcResult{status: resp.StatusCode, header: resp.Header, body: raw}
}

func (h *oidcHarness) consent(ch string, cr app.HydraConsentRequest) {
	h.t.Helper()
	if cr.ConsentRequestID == uuid.Nil {
		cr.ConsentRequestID = uuid.New()
	}
	h.hydra.consents[ch] = cr
	require.Equal(h.t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/consent?consent_challenge="+ch, "", nil).status)
}

func TestOIDCConsentGrantsTheDeclaredSetWithOnlyIntendedClaims(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	web := h.storedClient("alkemio-web-go")
	id, _ := h.user("ada@example.test")

	h.consent("C1", app.HydraConsentRequest{Subject: id, Client: web,
		RequestedScope: []string{"openid", "profile", "email", "offline_access", "alkemio"}, RequestedAudience: []string{"alkemio-web"}, ACR: "aal2"})
	acc := h.hydra.accepted["C1"]
	require.ElementsMatch(t, []any{"openid", "profile", "email", "offline_access", "alkemio"}, acc["grant_scope"])
	require.Equal(t, []any{"alkemio-web"}, acc["grant_access_token_audience"])
	u, err := h.lookups.FindByKratosID(ctx, id)
	require.NoError(t, err, "consent uses the already bound actor")
	want := map[string]any{"alkemio_actor_id": u.ID.String(), "email": "ada@example.test", "email_verified": true, "display_name": "Ada Lovelace"}
	session := acc["session"].(map[string]any)
	want["accepted_terms"] = false
	require.Equal(t, want, session["id_token"], "only the intended claims: no session wrapper")
	delete(want, "accepted_terms")
	want["identity_id"] = id.String()
	want[app.ClaimACR] = "aal2"
	require.Equal(t, want, session["access_token"])

	// Synapse is gone, so is its SSO client and its claim mapping.

	h.consent("C2", app.HydraConsentRequest{Subject: id, Client: web, RequestedScope: []string{"openid", "admin"}})
	require.Equal(t, "access_denied", h.hydra.rejected["C2"].Error)
	h.consent("C3", app.HydraConsentRequest{Subject: id, Client: web, RequestedScope: []string{"openid"}, RequestedAudience: []string{"urn:other"}})
	require.Equal(t, "access_denied", h.hydra.rejected["C3"].Error, "a requested audience is never mirrored")
}

// client-web signs in through the BFF client alkemio-web-go exactly as before the sign-in consent screen: Hydra's
// consent redirect is answered at once with the remembered grant, and no page, form or CSRF cookie is ever shown.
func TestOIDCClientWebSignInShowsNoConsentPage(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(context.Background()))
	id, _ := h.user("ada@example.test")
	h.hydra.consents["web"] = app.HydraConsentRequest{ConsentRequestID: uuid.New(), Subject: id, Client: h.storedClient("alkemio-web-go"),
		RequestedScope: []string{"openid", "profile", "email", "offline_access", "alkemio"}, RequestedAudience: []string{"alkemio-web"}}
	res := h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=web", "", nil)
	require.Equal(t, http.StatusFound, res.status, "the consent completes without a page")
	require.NotEmpty(t, res.header.Get("Location"))
	require.NotContains(t, string(res.body), "Continue to")
	for _, c := range res.header.Values("Set-Cookie") {
		require.NotContains(t, c, signinConsentCookie, "no consent form, so no CSRF cookie")
	}
	acc := h.hydra.accepted["web"]
	require.Equal(t, true, acc["remember"], "client-web's consent stays remembered as before")
	require.EqualValues(t, 3600, acc["remember_for"])
	require.ElementsMatch(t, []any{"openid", "profile", "email", "offline_access", "alkemio"}, acc["grant_scope"])
	require.Equal(t, []any{"alkemio-web"}, acc["grant_access_token_audience"])
}

// Two consent pages open in one browser share its one consent token, so the earlier page can still be answered.
// Two consent pages open in one browser each carry their own token and cookie, so both can be answered.
func TestOIDCConsentPagesOpenTogetherKeepTheirOwnTokens(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(context.Background()))
	reg := h.do(http.MethodPost, "/api/oidc/register", "", stockRegistrations()["Element X iOS"])
	require.Equal(t, http.StatusCreated, reg.status, string(reg.body))
	var client app.RegisteredClient
	require.NoError(t, json.Unmarshal(reg.body, &client))
	subject, _ := h.user("two-pages@example.test")
	csrf := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)
	var jar []*http.Cookie
	page := func(ch string) string {
		h.hydra.consents[ch] = app.HydraConsentRequest{ConsentRequestID: uuid.New(), Subject: subject, Client: h.storedClient(client.ClientID),
			RequestedScope: []string{apiScope, devPrefix + strings.ToUpper(ch)}}
		resp, err := h.client.Get(h.srv.URL + "/api/oidc/consent?consent_challenge=" + ch)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		require.Len(t, resp.Cookies(), 1)
		require.False(t, resp.Cookies()[0].Secure, "the harness origin is not HTTPS: Secure follows the session cookie setting")
		require.Zero(t, resp.Cookies()[0].MaxAge, "a session cookie: no expiry of its own")
		jar = append(jar, resp.Cookies()...)
		m := csrf.FindStringSubmatch(string(raw))
		require.Len(t, m, 2)
		return m[1]
	}
	first, second := page("pagea"), page("pageb")
	require.NotEqual(t, first, second, "each page has its own token")
	for ch, token := range map[string]string{"pagea": first, "pageb": second} {
		form := url.Values{"consent_challenge": {ch}, "csrf": {token}, "decision": {"continue"}}
		req, err := http.NewRequest(http.MethodPost, h.srv.URL+"/api/oidc/consent", strings.NewReader(form.Encode()))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range jar {
			req.AddCookie(c)
		}
		done, err := h.client.Do(req)
		require.NoError(t, err)
		_ = done.Body.Close()
		require.Equal(t, http.StatusFound, done.StatusCode, ch)
		require.Contains(t, h.hydra.accepted, ch)
	}
}

func TestOIDCHydraManagedClientUsesTheLegacyGrant(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	subject, cookie := h.user("external-client@example.test")
	actor, err := h.identity.Linked(t.Context(), subject)
	require.NoError(t, err)
	const id = "deployment-managed-client"
	h.hydra.clients[id] = map[string]any{
		"client_id": id, "scope": "openid profile email offline_access alkemio",
		"audience": []string{"external-api", "also-allowed"}, "token_endpoint_auth_method": "client_secret_basic",
	}
	client := h.storedClient(id)
	creates := h.hydra.creates
	h.hydra.logins["external"] = app.HydraLoginRequest{Client: client}
	result := h.do(http.MethodGet, "/api/oidc/login?login_challenge=external", cookie, nil)
	require.Equal(t, "https://hydra.test/login/accept?external", result.header.Get("Location"))
	require.Equal(t, subject.String(), h.hydra.accepted["external"]["subject"])

	scopes, aud := []string{"openid", "email", "alkemio"}, []string{"external-api"}
	h.consent("external-consent", app.HydraConsentRequest{Subject: subject, Client: client,
		RequestedScope: scopes, RequestedAudience: aud, ACR: "aal2"})
	accepted := h.hydra.accepted["external-consent"]
	require.Equal(t, []any{"openid", "email", "alkemio"}, accepted["grant_scope"])
	require.Equal(t, []any{"external-api"}, accepted["grant_access_token_audience"])
	session := accepted["session"].(map[string]any)
	idToken := session["id_token"].(map[string]any)
	access := session["access_token"].(map[string]any)
	require.Equal(t, "external-client@example.test", idToken["email"])
	require.Equal(t, "Ada Lovelace", idToken["display_name"])
	require.Equal(t, "Ada", idToken["given_name"])
	require.Equal(t, true, idToken["email_verified"])
	require.Equal(t, actor.String(), idToken[app.ClaimActorID])
	require.Equal(t, actor.String(), access[app.ClaimActorID])
	require.Equal(t, subject.String(), access["identity_id"])
	require.Equal(t, "aal2", access[app.ClaimACR])
	require.NotContains(t, access, "email_verified")
	require.Equal(t, "external-client@example.test", access["traits"].(map[string]any)["email"])
	require.Equal(t, http.StatusNoContent, h.hook(id, "authorization_code", subject, &actor, nil, nil).status)
	require.Equal(t, http.StatusNoContent, h.hook(id, "refresh_token", subject, &actor, scopes, aud).status)

	require.Equal(t, http.StatusForbidden, h.hook(id, "refresh_token", uuid.New(), nil, scopes, aud).status)
	rebound := uuid.New()
	result = h.hook(id, "refresh_token", subject, &rebound, scopes, aud)
	require.Equal(t, http.StatusOK, result.status, string(result.body))
	var updated struct{ Session app.HydraSessionIn }
	require.NoError(t, json.Unmarshal(result.body, &updated))
	require.Equal(t, actor.String(), updated.Session.AccessToken[app.ClaimActorID])
	require.Equal(t, actor.String(), updated.Session.IDToken[app.ClaimActorID])

	h.consent("profile-only", app.HydraConsentRequest{Subject: subject, Client: client, RequestedScope: []string{"openid"}})
	profile := h.hydra.accepted["profile-only"]["session"].(map[string]any)
	require.NotContains(t, profile["id_token"], app.ClaimActorID)
	require.NotContains(t, profile["access_token"], app.ClaimActorID)
	require.Equal(t, http.StatusNoContent, h.hook(id, "refresh_token", subject, nil, []string{"openid"}, nil).status)
	require.Equal(t, creates, h.hydra.creates, "Core does not provision the deployment's client")

	delete(h.hydra.clients, id)
	require.Equal(t, http.StatusForbidden, h.hook(id, "refresh_token", subject, &actor, scopes, aud).status)
}

// The device grammar under test is the seeded matrix-device row's device_pattern (generated 0001 loaded by
// testkit.RegistryDatabase, read by core's declaration reader) — not a literal in this file.
func TestOIDCMatrixConsentPolicyOnEveryPath(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	element := h.storedClient("element-web")
	id, _ := h.unboundUser("bob@example.test")
	dev := devPrefix + "EARPxF4gtM"

	h.consent("M9", app.HydraConsentRequest{Subject: id, Client: element, RequestedScope: []string{apiScope, dev}})
	require.Equal(t, "access_denied", h.hydra.rejected["M9"].Error, "a subject with no linked actor gets no device")
	_, err := h.lookups.FindByKratosID(ctx, id)
	require.Error(t, err, "Matrix clients never provision actors")
	h.bindUser(id)
	bob, err := h.identity.Linked(ctx, id)
	require.NoError(t, err)

	family := uuid.New()
	h.consent("M1", app.HydraConsentRequest{ConsentRequestID: family, Subject: id, Client: element, RequestedScope: []string{apiScope, dev}})
	acc := h.hydra.accepted["M1"]
	require.Equal(t, []any{apiScope, dev, "offline_access"}, acc["grant_scope"])
	require.Equal(t, map[string]any{"access_token": map[string]any{app.ClaimConsentRequestID: family.String()}}, acc["session"],
		"the grant family's consent request id is stamped into the access token only")
	h.hydra.consents["M0"] = app.HydraConsentRequest{Subject: id, Client: element, RequestedScope: []string{apiScope, dev}}
	require.Equal(t, http.StatusServiceUnavailable, h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=M0", "", nil).status,
		"a device grant Hydra gave no consent request id is never accepted")
	require.NotContains(t, h.hydra.accepted, "M0")
	require.Equal(t, []any{matrixAud}, acc["grant_access_token_audience"])
	row, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), bob, "EARPxF4gtM")
	require.NoError(t, err)
	claimed := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: family},
		RequesterID: bob, EffectiveID: bob, Subject: id, DeviceID: "EARPxF4gtM", State: app.DeviceGrantClaiming}
	require.Equal(t, claimed, *row, "consent claims the device's family before accepting it and does not make it live")
	require.Equal(t, http.StatusNoContent, h.hook("element-web", "authorization_code", id, nil,
		[]string{apiScope, dev}, []string{matrixAud}, family).status)
	row, err = h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), bob, "EARPxF4gtM")
	require.NoError(t, err)
	claimed.State = app.DeviceGrantLive
	require.Equal(t, claimed, *row, "the code exchange makes exactly that family live")
	h.consent("M2", app.HydraConsentRequest{Subject: id, Client: element, RequestedScope: []string{apiScope, dev}})
	require.Equal(t, "access_denied", h.hydra.rejected["M2"].Error, "a device bound to one family refuses another: a fresh sign-in is a fresh device")
	require.Equal(t, "/login?app_signin=failed", h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=M1", "", nil).header.Get("Location"),
		"replaying the handled challenge fails at the provider")
	row, err = h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), bob, "EARPxF4gtM")
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantLive, row.State, "and leaves the live family as it was")
	require.NoError(t, h.store.DeviceGrants().MarkDeviceGrantRevoked(h.deviceContext(ctx), *row))
	h.consent("M3", app.HydraConsentRequest{ConsentRequestID: family, Subject: id, Client: element, RequestedScope: []string{apiScope, dev}})
	require.Equal(t, "access_denied", h.hydra.rejected["M3"].Error, "a revoked device family is terminal")
	h.consent("M4", app.HydraConsentRequest{Subject: uuid.Nil, Client: element, RequestedScope: []string{apiScope, devPrefix + "OTHER"}})
	require.Equal(t, "access_denied", h.hydra.rejected["M4"].Error, "a subject that is no identity gets no device")

	forged := element
	forged.Metadata = map[string]any{policyMeta: "forged"}
	cases := map[string]app.HydraConsentRequest{
		"undeclared scope":    {RequestedScope: []string{apiScope, dev, "openid"}},
		"no device":           {RequestedScope: []string{apiScope}},
		"two devices":         {RequestedScope: []string{apiScope, dev, devPrefix + "SECOND"}},
		"empty device":        {RequestedScope: []string{apiScope, devPrefix}},
		"space in device":     {RequestedScope: []string{apiScope, devPrefix + "a b"}},
		"pipe in device":      {RequestedScope: []string{apiScope, devPrefix + "x|y"}},
		"quote in device":     {RequestedScope: []string{apiScope, devPrefix + `P"Q`}},
		"backslash in device": {RequestedScope: []string{apiScope, devPrefix + `P\Q`}},
		"control in device":   {RequestedScope: []string{apiScope, devPrefix + "P\x01Q"}},
		"newline in device":   {RequestedScope: []string{apiScope, devPrefix + "P\nQ"}},
		"api scope missing":   {RequestedScope: []string{dev}},
		"foreign audience":    {RequestedScope: []string{apiScope, dev}, RequestedAudience: []string{"alkemio-web"}},
		"unknown provenance":  {RequestedScope: []string{apiScope, dev}, Client: forged},
		"undeclared client":   {RequestedScope: []string{apiScope, dev}, Client: app.HydraClient{ClientID: "curl-made", Scope: "*"}},
		"remembered two devs": {Skip: true, RequestedScope: []string{apiScope, dev, devPrefix + "SECOND"}},
	}
	for name, cr := range cases {
		t.Run(name, func(t *testing.T) {
			if cr.Client.ClientID == "" {
				cr.Client = element
			}
			cr.Subject = id
			ch := "neg-" + strings.ReplaceAll(name, " ", "-")
			h.consent(ch, cr)
			require.Equal(t, "access_denied", h.hydra.rejected[ch].Error)
			require.NotContains(t, h.hydra.accepted, ch)
		})
	}
	h.pool.Close()
	h.hydra.consents["M5"] = app.HydraConsentRequest{ConsentRequestID: uuid.New(), Subject: id, Client: element,
		RequestedScope: []string{apiScope, devPrefix + "FRESH"}}
	require.Equal(t, http.StatusServiceUnavailable, h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=M5", "", nil).status,
		"an unreadable actor link or device row is a provider failure, never an accepted device")
	require.NotContains(t, h.hydra.accepted, "M5")
}

// hook calls the token hook as Hydra does; a device grant's exchange passes the consent family its access token carries.
func (h *oidcHarness) hook(client, grant string, subject uuid.UUID, actor *uuid.UUID, scopes, aud []string, family ...uuid.UUID) oidcResult {
	h.t.Helper()
	extra := map[string]any{"email": "ada@example.test"}
	if actor != nil {
		extra["alkemio_actor_id"] = *actor
	}
	if len(family) > 0 {
		extra[app.ClaimConsentRequestID] = family[0]
	}
	request := map[string]any{"client_id": client, "grant_types": []string{grant}, "granted_scopes": scopes, "granted_audience": aud}
	if grant == "authorization_code" { // Hydra v26.2.0 grants the scopes only after the hook (fosite flow_authorize_code_token.go:132)
		request["requested_scopes"], request["granted_scopes"] = scopes, []string{}
	}
	return h.do(http.MethodPost, "/api/oidc/hook", "", map[string]any{
		"session": map[string]any{"extra": extra,
			"id_token": map[string]any{"subject": subject, "id_token_claims": map[string]any{"amr": nil}, "headers": map[string]any{}}},
		"request": request})
}

type hookContextClients struct {
	clients   app.OIDCClients
	addresses chan [2]netip.Addr
}

func (c hookContextClients) OIDCClients(ctx context.Context) ([]app.OIDCClientRow, error) {
	return c.clients.OIDCClients(ctx)
}

func (c hookContextClients) OIDCClient(ctx context.Context, clientID string) (*app.OIDCClientRow, error) {
	c.addresses <- [2]netip.Addr{app.ClientIPFrom(ctx), app.EndUserIPFrom(ctx)}
	return c.clients.OIDCClient(ctx, clientID)
}

func TestOIDCTokenHookWithoutHeaderKeepsServiceAddressAttribution(t *testing.T) {
	h := newOIDCHarness(t)
	id, _ := h.user("hook@example.test")
	actor, err := h.identity.Linked(t.Context(), id)
	require.NoError(t, err)
	addresses := make(chan [2]netip.Addr, 1)
	h.svc.Clients = hookContextClients{clients: h.svc.Clients, addresses: addresses}
	response := h.hook("alkemio-web-go", "authorization_code", id, &actor, nil, nil)
	require.Equal(t, http.StatusNoContent, response.status)
	observed := <-addresses
	require.True(t, observed[0].IsValid(), "retain the derived service address for logs")
	require.False(t, observed[1].IsValid(), "the provider address is not an end-user address")
}

func TestOIDCTokenHookNeverEchoesTheSessionAndReappliesTheRuleOnRefresh(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	id, _ := h.user("ada@example.test")
	res, err := h.identity.Linked(ctx, id)
	require.NoError(t, err)
	actor := res
	scopes, aud := []string{"openid", "profile", "email", "offline_access", "alkemio"}, []string{"alkemio-web"}
	refresh := func(scopes, aud []string, subject, actor uuid.UUID) int {
		return h.hook("alkemio-web-go", "refresh_token", subject, &actor, scopes, aud).status
	}
	require.Equal(t, http.StatusNoContent, h.hook("alkemio-web-go", "authorization_code", id, &actor, nil, nil).status,
		"code exchange keeps the consent-time claims")
	require.Equal(t, http.StatusNoContent, refresh(scopes, aud, id, actor))
	changed := h.do(http.MethodPost, "/api/oidc/hook", "", map[string]any{
		"session": map[string]any{"extra": map[string]any{app.ClaimActorID: uuid.New(), "email": "ada@example.test", app.ClaimACR: "aal2"},
			"id_token": map[string]any{"subject": id}},
		"request": map[string]any{"client_id": "alkemio-web-go", "grant_types": []string{"refresh_token"},
			"granted_scopes": scopes, "granted_audience": aud}})
	require.Equal(t, http.StatusOK, changed.status)
	var out map[string]map[string]map[string]any
	require.NoError(t, json.Unmarshal(changed.body, &out))
	require.Equal(t, map[string]any{"alkemio_actor_id": actor.String(), "email": "ada@example.test", "display_name": "Ada Lovelace", "accepted_terms": false}, out["session"]["id_token"])
	require.Equal(t, id.String(), out["session"]["access_token"]["identity_id"])
	require.NotContains(t, out["session"]["access_token"], "accepted_terms")
	require.Equal(t, "aal2", out["session"]["access_token"][app.ClaimACR])
	require.Equal(t, http.StatusForbidden, refresh(scopes, aud, uuid.New(), actor), "an unlinked subject cannot refresh")
	require.Equal(t, http.StatusForbidden, refresh(append(slices.Clone(scopes), "admin"), aud, id, actor),
		"a stored scope the declared rule does not give")
	require.Equal(t, http.StatusForbidden, refresh(scopes, []string{matrixAud}, id, actor), "a stored audience outside the declaration")

	dev := devPrefix + "EARPxF4gtM"
	require.Equal(t, http.StatusNoContent,
		h.hook("element-web", "refresh_token", id, nil, []string{apiScope, dev, "offline_access"}, []string{matrixAud}).status,
		"a Matrix client keeps its claims")
	require.Equal(t, http.StatusForbidden,
		h.hook("element-web", "refresh_token", id, nil, []string{apiScope, dev, devPrefix + "TWO", "offline_access"}, []string{matrixAud}).status)

	h.hydra.clients["alkemio-web-go"]["metadata"] = map[string]any{}
	require.Equal(t, http.StatusForbidden, refresh(scopes, aud, id, actor), "a provider client without core provenance cannot refresh")
	require.Equal(t, http.StatusForbidden, h.hook("machine-client", "client_credentials", uuid.Nil, nil, nil, nil).status,
		"an undeclared client is denied on every grant")
}

func TestOIDCHydraManagedExchangeOfAnUnlinkedSubjectAdmitsItsActor(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	const id = "deployment-managed-client"
	h.hydra.clients[id] = map[string]any{"client_id": id, "scope": "openid offline_access alkemio", "audience": []string{"external-api"}}
	unlinked, actor := uuid.New(), uuid.New()
	require.Equal(t, http.StatusForbidden, h.hook(id, "authorization_code", unlinked, &actor, nil, nil).status,
		"an exchange that carries an actor is admitted for it, linked or not")
	require.Equal(t, http.StatusNoContent, h.hook(id, "authorization_code", unlinked, nil, nil, nil).status,
		"an identity-only grant names no actor and keeps its empty success")
	subject, _ := h.user("ada@example.test")
	linked, err := h.identity.Linked(t.Context(), subject)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, h.hook(id, "authorization_code", subject, &linked, nil, nil).status, "the linked actor")
	require.Equal(t, http.StatusForbidden, h.hook(id, "authorization_code", subject, &actor, nil, nil).status,
		"an actor the subject is not linked to")
}

func TestOIDCSecondFactorResetEndsEveryClientsEarlierSignIn(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := t.Context()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	subject, cookie := h.user("ada@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	const external = "deployment-managed-client"
	h.hydra.clients[external] = map[string]any{"client_id": external, "scope": "openid offline_access alkemio", "audience": []string{"external-api"}}
	dev := devPrefix + "EARPxF4gtM"
	type grant struct {
		client       string
		scopes, aud  []string
		actorClaimed bool
	}
	grants := map[string]grant{
		"web client":             {"alkemio-web-go", []string{"openid", "profile", "email", "offline_access", "alkemio"}, []string{"alkemio-web"}, true},
		"Matrix device":          {"element-web", []string{apiScope, dev, "offline_access"}, []string{matrixAud}, false},
		"third-party API access": {external, []string{"openid", "offline_access", "alkemio"}, []string{"external-api"}, true},
		"third-party sign-in":    {external, []string{"openid", "offline_access"}, nil, false},
	}
	refresh := func(name string, signedIn int64) int {
		t.Helper()
		g, extra := grants[name], map[string]any{"email": "ada@example.test"}
		if g.actorClaimed {
			extra[app.ClaimActorID] = actor
		}
		if signedIn != 0 {
			extra[app.ClaimAuthenticatedAt] = signedIn
		}
		return h.do(http.MethodPost, "/api/oidc/hook", "", map[string]any{
			"session": map[string]any{"extra": extra, "id_token": map[string]any{"subject": subject}},
			"request": map[string]any{"client_id": g.client, "grant_types": []string{"refresh_token"},
				"granted_scopes": g.scopes, "granted_audience": g.aud}}).status
	}
	signIn := func(challenge string) string {
		t.Helper()
		h.hydra.logins[challenge] = app.HydraLoginRequest{Client: h.storedClient("element-web")}
		return h.do(http.MethodGet, "/api/oidc/login?login_challenge="+challenge, cookie, nil).header.Get("Location")
	}
	before := time.Now().Add(-time.Hour).Unix()
	for name := range grants {
		require.Equal(t, http.StatusNoContent, refresh(name, before), name)
	}
	// Each refresh reads its client, then admits the linked actor in the one statement that finds it; a Hydra-managed
	// client is known by its missing policy marker, without reading the registration template (#288).
	for name, want := range map[string]int{"Matrix device": 2, "third-party API access": 2, "third-party sign-in": 2} {
		g, in, stats := grants[name], &app.HydraHookRequest{}, new(app.SQLStats)
		in.Request.ClientID, in.Request.GrantTypes, in.Request.GrantedScopes, in.Request.GrantedAudience = g.client, []string{"refresh_token"}, g.scopes, g.aud
		in.Session.IDToken.Subject, in.Session.Extra = subject, map[string]any{app.ClaimAuthenticatedAt: before}
		if g.actorClaimed {
			in.Session.Extra[app.ClaimActorID] = actor
		}
		_, err := h.svc.Hook(app.WithSQLStats(ctx, stats), in)
		require.NoError(t, err, name)
		count, _ := stats.Snapshot()
		require.Equal(t, want, count, "%s: statements of a refresh", name)
	}
	require.Equal(t, "https://hydra.test/login/accept?E1", signIn("E1"))

	var cutoff int64
	require.NoError(t, h.pool.QueryRow(ctx, `UPDATE identity_binding SET platform_sessions_not_before=now() WHERE actor_id=$1
 RETURNING floor(EXTRACT(epoch FROM platform_sessions_not_before))::bigint`, actor).Scan(&cutoff))
	for name := range grants {
		require.Equal(t, http.StatusForbidden, refresh(name, before), "%s: a sign-in before the reset", name)
		require.Equal(t, http.StatusForbidden, refresh(name, 0), "%s: a grant without its sign-in instant", name)
		require.Equal(t, http.StatusNoContent, refresh(name, cutoff+1), "%s: a sign-in after the reset", name)
	}
	require.Contains(t, signIn("E2"), "refresh=true", "a Matrix sign-in on a session from before the reset authenticates again")
	h.consent("E5", app.HydraConsentRequest{Subject: subject, Client: h.storedClient(external), RequestedScope: []string{"openid", "offline_access"},
		Context: app.HydraLoginContext{AuthenticatedAt: cutoff + 1}})
	signInOnly := h.hydra.accepted["E5"]["session"].(map[string]any)["access_token"].(map[string]any)
	require.Equal(t, float64(cutoff+1), signInOnly[app.ClaimAuthenticatedAt], "a sign-in-only grant carries its sign-in instant")
	exchange := func(extra map[string]any) int {
		return h.do(http.MethodPost, "/api/oidc/hook", "", map[string]any{
			"session": map[string]any{"extra": extra, "id_token": map[string]any{"subject": subject}},
			"request": map[string]any{"client_id": external, "grant_types": []string{"authorization_code"},
				"requested_scopes": []string{"openid", "offline_access"}, "granted_scopes": []string{}}}).status
	}
	require.Equal(t, http.StatusNoContent, exchange(signInOnly), "a sign-in-only grant from after the reset is exchanged")
	require.Equal(t, http.StatusForbidden, exchange(map[string]any{app.ClaimAuthenticatedAt: before}), "one from before it is not")

	h.consent("E3", app.HydraConsentRequest{Subject: subject, Client: h.storedClient("element-web"), RequestedScope: []string{apiScope, dev},
		Context: app.HydraLoginContext{AuthenticatedAt: cutoff + 1}})
	session := h.hydra.accepted["E3"]["session"].(map[string]any)
	require.Equal(t, float64(cutoff+1), session["access_token"].(map[string]any)[app.ClaimAuthenticatedAt],
		"a device grant carries its sign-in instant in the access token only")
	require.NotContains(t, session, "id_token")
	h.hydra.tokens["E4"] = map[string]any{"active": true, "sub": subject.String(), "client_id": "element-web", "token_use": "access_token",
		"scope": apiScope + " " + dev + " offline_access", "ext": map[string]any{app.ClaimConsentRequestID: uuid.NewString(), app.ClaimAuthenticatedAt: cutoff + 1}}
	principal, err := h.svc.Authenticate(h.deviceContext(ctx), "E4")
	require.NoError(t, err)
	require.Equal(t, cutoff+1, principal.AuthenticatedAt, "a Matrix request reads its grant's sign-in instant")
}

func TestOIDCIssuanceReadsCurrentBinding(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := t.Context()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	subject, cookie := h.user("oidc-binding@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	for _, state := range []string{"bound", "unconfirmed", "rebound", "retired", "missing"} {
		if state != "bound" && state != "missing" {
			require.NoError(t, h.store.WithIdentityCaptureWrite(ctx, subject, func(ctx context.Context, tx app.IdentityCaptureTx) error {
				if state == "retired" {
					return tx.RetireIdentityBinding(ctx)
				}
				return tx.ReconcileIdentityBinding(ctx, state == "rebound", h.coreActor)
			}))
		}
		if state == "missing" {
			subject, cookie = h.unboundUser("oidc-unbound@example.test")
		}
		for _, profile := range []struct {
			client           string
			scopes, audience []string
			claim            *uuid.UUID
		}{
			{"element-web", []string{apiScope, devPrefix + "DEV" + strings.ToUpper(state), "offline_access"}, []string{matrixAud}, nil},
			{"alkemio-web-go", []string{"openid", "profile", "email", "offline_access", "alkemio"}, []string{"alkemio-web"}, &actor},
		} {
			t.Run(state+"/"+profile.client, func(t *testing.T) {
				challenge := state + "-" + profile.client
				h.hydra.logins[challenge] = app.HydraLoginRequest{Client: h.storedClient(profile.client), Skip: true, Subject: &subject}
				require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge="+challenge, cookie, nil).status)
				status := http.StatusNoContent
				if state == "retired" || state == "missing" {
					status = http.StatusForbidden
					require.Equal(t, "access_denied", h.hydra.rejected[challenge].Error)
					require.NotContains(t, h.hydra.accepted, challenge)
				} else {
					require.Equal(t, subject.String(), h.hydra.accepted[challenge]["subject"])
				}
				var family []uuid.UUID
				if profile.claim == nil && status == http.StatusNoContent { // the device the exchange makes live
					family = []uuid.UUID{uuid.New()}
					h.consent(challenge+"-consent", app.HydraConsentRequest{ConsentRequestID: family[0], Subject: subject,
						Client: h.storedClient(profile.client), RequestedScope: profile.scopes[:2]})
				}
				for _, grant := range []string{"authorization_code", "refresh_token"} {
					scopes := profile.scopes
					if grant == "authorization_code" && profile.claim == nil { // the exchange carries the requested scopes
						scopes = scopes[:2]
					}
					reply := h.hook(profile.client, grant, subject, profile.claim, scopes, profile.audience, family...)
					require.Equal(t, status, reply.status, grant)
					if status == http.StatusNoContent {
						require.Empty(t, reply.body)
					}
				}
			})
		}
	}
}

type unavailableOIDCBinding struct{}

func (unavailableOIDCBinding) LinkedActor(context.Context, uuid.UUID) (uuid.UUID, error) {
	return uuid.Nil, domain.ErrUnavailable
}

func (unavailableOIDCBinding) AdmitActor(context.Context, uuid.UUID, *uuid.UUID, bool) ([]app.SecondFactorSetting, error) {
	return nil, domain.ErrUnavailable
}

func (unavailableOIDCBinding) AdmitLinkedActor(context.Context, uuid.UUID) (app.LinkedIdentity, bool, error) {
	return app.LinkedIdentity{}, false, domain.ErrUnavailable
}

func TestOIDCDeviceIssuanceBindingUnavailable(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	subject, cookie := h.user("oidc-unavailable@example.test")
	h.svc.Identity, h.svc.Admission = app.NewLinkedIdentityService(unavailableOIDCBinding{}), unavailableOIDCBinding{}
	h.hydra.logins["unavailable-link"] = app.HydraLoginRequest{Client: h.storedClient("element-web")}
	login := h.do(http.MethodGet, "/api/oidc/login?login_challenge=unavailable-link", cookie, nil)
	require.Equal(t, http.StatusServiceUnavailable, login.status)
	require.NotContains(t, h.hydra.accepted, "unavailable-link")
	require.NotContains(t, h.hydra.rejected, "unavailable-link")
	for _, grant := range []string{"authorization_code", "refresh_token"} {
		reply := h.hook("element-web", grant, subject, nil, []string{apiScope, devPrefix + "DEVICE", "offline_access"}, []string{matrixAud})
		require.Equal(t, http.StatusInternalServerError, reply.status, grant)
		var body map[string]string
		require.NoError(t, json.Unmarshal(reply.body, &body))
		require.Equal(t, "server_error", body["error"])
		require.Equal(t, http.StatusForbidden,
			h.hook("element-web", grant, uuid.Nil, nil, []string{apiScope, devPrefix + "DEVICE", "offline_access"}, []string{matrixAud}).status)
	}
}

// elementXRegistration is Element X Android's registration request (v26.12.0).
func elementXRegistration() *app.ClientRegistration {
	return &app.ClientRegistration{ClientName: "Element X", ApplicationType: "native", TokenEndpointAuthMethod: "none",
		RedirectURIs: []string{"io.element.android:/"}, ResponseTypes: []string{"code"},
		GrantTypes: []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:device_code"},
		ClientURI:  "https://element.io/apps/android", LogoURI: "https://element.io/mobile-icon.png",
		TosURI: "https://element.io/acceptable-use-policy-terms", PolicyURI: "https://element.io/privacy"}
}

// stockRegistrations are the registration requests of every stock Element client and build, read from source.
func stockRegistrations() map[string]*app.ClientRegistration {
	with := func(m *app.ClientRegistration, change func(*app.ClientRegistration)) *app.ClientRegistration {
		change(m)
		return m
	}
	desktop := func(name, scheme string) *app.ClientRegistration {
		return &app.ClientRegistration{ClientName: name, ApplicationType: "native", TokenEndpointAuthMethod: "none",
			RedirectURIs: []string{scheme + ":/vector/webapp/?no_universal_links=true"}, ResponseTypes: []string{"code"},
			GrantTypes: []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:device_code"},
			ClientURI:  "https://element.io", LogoURI: "https://app.element.io/vector-icons/1024.png",
			TosURI: "https://element.io/privacy", PolicyURI: "https://element.io/cookie-policy"}
	}
	web := func(origin string) *app.ClientRegistration {
		return &app.ClientRegistration{ClientName: "Element", ApplicationType: "web", TokenEndpointAuthMethod: "none",
			RedirectURIs: []string{origin + "/?no_universal_links=true"}, ResponseTypes: []string{"code"},
			GrantTypes: []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:device_code"},
			ClientURI:  origin, LogoURI: origin + "/vector-icons/1024.png"}
	}
	ios := func(bundle string) *app.ClientRegistration {
		return with(elementXRegistration(), func(m *app.ClientRegistration) {
			m.RedirectURIs, m.ClientURI = []string{"https://element.io/oauth/ios/" + bundle}, "https://element.io/apps/ios"
		})
	}
	return map[string]*app.ClientRegistration{
		"Element X Android": elementXRegistration(),
		"Element X Android nightly": with(elementXRegistration(), func(m *app.ClientRegistration) {
			m.ClientName, m.RedirectURIs = "Element X nightly", []string{"io.element.android.nightly:/"}
		}),
		"Element X iOS":               ios("io.element.elementx"),
		"Element X iOS nightly":       ios("io.element.elementx.nightly"),
		"Element Desktop":             desktop("Element", "io.element.desktop"),
		"Element Desktop Nightly":     desktop("Element Nightly", "io.element.nightly"),
		"Element Web, app.element.io": web("https://app.element.io"),
		"Element Web, self-hosted":    web("https://chat.example.org"),
	}
}

func TestMountedOIDCOpenRegistrationAdmitsEveryStockClientAndRefusesOnlyHarm(t *testing.T) {
	h := newOIDCHarness(t)
	refused := map[string]func(*app.ClientRegistration){
		"confidential client":       func(m *app.ClientRegistration) { m.TokenEndpointAuthMethod = "client_secret_basic" },
		"credentials in a redirect": func(m *app.ClientRegistration) { m.RedirectURIs = []string{"https://u:p@element.io/cb"} },
		"fragment in a redirect":    func(m *app.ClientRegistration) { m.RedirectURIs = []string{"https://element.io/cb#x"} },
		"relative redirect":         func(m *app.ClientRegistration) { m.RedirectURIs = []string{"/cb"} },
		"no redirect":               func(m *app.ClientRegistration) { m.RedirectURIs = nil },
		"credentials in client_uri": func(m *app.ClientRegistration) { m.ClientURI = "https://u:p@element.io" },
		"implicit flow":             func(m *app.ClientRegistration) { m.ResponseTypes = []string{"token"} },
		"client credentials":        func(m *app.ClientRegistration) { m.GrantTypes = []string{"client_credentials"} },
	}
	for name, mutate := range refused {
		request := elementXRegistration()
		mutate(request)
		result := h.do(http.MethodPost, "/api/oidc/register", "", request)
		require.Equal(t, http.StatusBadRequest, result.status, name)
		require.Contains(t, string(result.body), "invalid_client_metadata", name)
	}
	require.Zero(t, h.hydra.creates, "refusals create nothing")

	ids := map[string]string{}
	for name, request := range stockRegistrations() {
		body, err := json.Marshal(request)
		require.NoError(t, err)
		var withUnknown map[string]any
		require.NoError(t, json.Unmarshal(body, &withUnknown))
		withUnknown["software_id"] = "ignored" // RFC 7591 §2: unknown metadata is ignored
		withUnknown["client_secret"] = "never-passed"
		result := h.do(http.MethodPost, "/api/oidc/register", "", withUnknown)
		require.Equal(t, http.StatusCreated, result.status, name+": "+string(result.body))
		require.NotContains(t, string(result.body), "registration_access_token")
		require.NotContains(t, string(result.body), "never-passed")
		var client app.RegisteredClient
		require.NoError(t, json.Unmarshal(result.body, &client))
		require.Regexp(t, `^matrix-[0-9a-f]{32}$`, client.ClientID, name)
		require.NotContains(t, ids, client.ClientID, "different apps get different clients")
		ids[client.ClientID] = name
		stored := h.storedClient(client.ClientID)
		require.Equal(t, "matrix-client@1", stored.Metadata[policyMeta], name)
		require.Equal(t, []string{matrixAud}, stored.Audience, name)
		require.Equal(t, "*", stored.Scope, name)
		require.Equal(t, request.RedirectURIs, stored.RedirectURIs, name)
		require.NotContains(t, h.hydra.clients[client.ClientID], "software_id", name)
		require.NotContains(t, h.hydra.clients[client.ClientID], "client_secret", name)
	}
	require.Equal(t, len(stockRegistrations()), h.hydra.creates)

	// Identical metadata: retries and concurrent installs of an app already registered reuse its provider client.
	creates := h.hydra.creates
	var wg sync.WaitGroup
	results := make([]oidcResult, 9)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = h.do(http.MethodPost, "/api/oidc/register", "", stockRegistrations()["Element X iOS"])
		}(i)
	}
	wg.Wait()
	var iOS string
	for _, result := range results {
		require.Equal(t, http.StatusCreated, result.status, string(result.body))
		var client app.RegisteredClient
		require.NoError(t, json.Unmarshal(result.body, &client))
		require.Equal(t, "Element X iOS", ids[client.ClientID])
		iOS = client.ClientID
	}
	require.Equal(t, creates, h.hydra.creates, "no new provider client")

	// Fresh metadata whose create succeeds but loses its reply: concurrent installs still get one provider client.
	fresh := stockRegistrations()["Element X iOS"]
	fresh.ClientURI = "https://element.io/apps/ios/fresh"
	h.hydra.loseReply = true
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = h.do(http.MethodPost, "/api/oidc/register", "", fresh)
		}(i)
	}
	wg.Wait()
	freshIDs := map[string]bool{}
	for _, result := range results {
		require.Equal(t, http.StatusCreated, result.status, string(result.body))
		var client app.RegisteredClient
		require.NoError(t, json.Unmarshal(result.body, &client))
		freshIDs[client.ClientID] = true
	}
	require.Len(t, freshIDs, 1, "one client for identical fresh metadata")
	h.hydra.mu.Lock()
	created, armed := h.hydra.creates, h.hydra.loseReply
	h.hydra.mu.Unlock()
	require.Equal(t, creates+1, created, "exactly one new provider client")
	require.False(t, armed, "the create ran and its reply was lost")

	// A registered client takes the matrix-device consent rule; a provider copy changed outside core does not.
	subject, _ := h.user("open-registration@example.test")
	cancelled := h.confirmConsent("cancelled", app.HydraConsentRequest{Subject: subject, Client: h.storedClient(iOS),
		RequestedScope: []string{apiScope, devPrefix + "CANCELLED"}}, "cancel")
	require.Equal(t, http.StatusFound, cancelled.status)
	require.Contains(t, h.hydra.rejected, "cancelled")
	require.NotContains(t, h.hydra.accepted, "cancelled")
	actor, err := h.identity.Linked(context.Background(), subject)
	require.NoError(t, err)
	_, err = h.store.DeviceGrants().DeviceGrant(h.deviceContext(context.Background()), actor, "CANCELLED")
	require.ErrorIs(t, err, domain.ErrNotFound, "a cancelled consent claims no device")
	forged := h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=cancelled", "", nil)
	require.Equal(t, http.StatusOK, forged.status, "a registered client is never accepted without the page")
	registered := h.confirmConsent("registered", app.HydraConsentRequest{Subject: subject, Client: h.storedClient(iOS),
		RequestedScope: []string{apiScope, devPrefix + "IOSDEVICE"}}, "continue")
	require.Equal(t, http.StatusFound, registered.status)
	require.Contains(t, h.hydra.accepted, "registered")
	require.Equal(t, false, h.hydra.accepted["registered"]["remember"], "a registered client's consent is never remembered")
	h.hydra.clients[iOS]["audience"] = []any{"urn:alkemio:other"}
	h.confirmConsent("tampered", app.HydraConsentRequest{Subject: subject, Client: h.storedClient(iOS),
		RequestedScope: []string{apiScope, devPrefix + "IOSDEVICE2"}}, "continue")
	require.Contains(t, h.hydra.rejected, "tampered")

	// A provider client a removed per-app row created keeps its grants: core still applies the Matrix template.
	h.hydra.clients["element-x-android"] = map[string]any{"client_id": "element-x-android", "scope": "*",
		"audience": []any{matrixAud}, "token_endpoint_auth_method": "none", "redirect_uris": []any{"io.element.android:/"},
		"grant_types": []any{"authorization_code", "refresh_token"}, "response_types": []any{"code"},
		"metadata": map[string]any{policyMeta: "element-x-android@26.10.0"}}
	h.confirmConsent("legacy", app.HydraConsentRequest{Subject: subject, Client: h.storedClient("element-x-android"),
		RequestedScope: []string{apiScope, devPrefix + "LEGACY"}}, "continue")
	require.Contains(t, h.hydra.accepted, "legacy", fmt.Sprint(h.hydra.rejected["legacy"]))
}

func TestOIDCProvisioningIsTheOneProvisionerAndFailsClosedOnMismatch(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	h.hydra.precreate = true
	require.NoError(t, h.svc.EnsureProvisioned(ctx), "a replica that loses the create race adopts the identical client")
	require.NoError(t, h.svc.EnsureProvisioned(ctx), "idempotent")
	require.Equal(t, 4, h.hydra.creates, "BFF, Messenger, self-hosted Element Web and Classic provision once")
	require.NotContains(t, h.hydra.clients, app.MatrixClientTemplate, "the template is never a provider client")
	classic := h.storedClient(classicClient)
	require.Equal(t, "48h0m0s", classic.AuthCodeAccessTokenLifespan)
	require.Empty(t, classic.RefreshRefreshTokenLifespan)
	require.Equal(t, []string{"http://element.test/", "http://element.test/?no_universal_links=true"},
		h.storedClient("element-web").RedirectURIs, "Element Web v1.12.32 callback and root URI are both provisioned exactly")

	require.Equal(t, "10m0s", h.hydra.clients["alkemio-web-go"]["refresh_token_grant_access_token_lifespan"])
	h.hydra.clients["alkemio-web-go"]["refresh_token_grant_refresh_token_lifespan"] = "720h0m0s"
	require.ErrorIs(t, h.svc.EnsureProvisioned(ctx), domain.ErrConflict, "a provider-side lifespan change is refused")
	h.hydra.clients["alkemio-web-go"]["refresh_token_grant_refresh_token_lifespan"] = "336h0m0s"
	h.hydra.clients["alkemio-web-go"]["metadata"] = map[string]any{}
	require.Error(t, h.svc.EnsureProvisioned(ctx), "a client without core provenance is refused, not adopted")

	require.Equal(t, "https://hydra.test/logout/accept?O1", h.do(http.MethodGet, "/api/oidc/logout?logout_challenge=O1", "", nil).header.Get("Location"))
}

func TestOIDCMalformedDeclarationFailsClosed(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	h.svc.Clients = h.store.OIDCClients(map[string]string{"public_origin": "http://core.test"})
	require.NoError(t, h.svc.EnsureProvisioned(ctx), "the static Element Web client is only configured on declared deployments")
	require.NotContains(t, h.hydra.clients, "element-web")
	h.svc.Clients = h.store.OIDCClients(map[string]string{"public_origin": "http://core.test", "element_web_origin": ""})
	require.ErrorIs(t, h.svc.EnsureProvisioned(ctx), domain.ErrInvalid, "an explicitly empty Element Web origin is invalid")
	h.svc.Clients = h.store.OIDCClients(oidcPlaceholders)
	mutate := func(namespace, name, expr string, args ...any) {
		t.Helper()
		_, err := h.pool.Exec(ctx, `UPDATE attribute_type SET options = `+expr+` WHERE namespace = '`+namespace+`' AND name = '`+name+`'`, args...)
		require.NoError(t, err)
	}
	var seeded string
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT options::text FROM attribute_type WHERE namespace = 'oidc.client' AND name = 'element-web'`).Scan(&seeded))
	for name, edit := range map[string]string{
		"placeholder in policy": `jsonb_set($1::jsonb, '{policy_ref}', '"{{public_origin}}"')`,
		"undeclared consent":    `jsonb_set($1::jsonb, '{consent_ref}', '"nope"')`,
	} {
		mutate("oidc.client", "element-web", edit, seeded)
		require.ErrorIs(t, h.svc.EnsureProvisioned(ctx), domain.ErrInvalid, name)
	}
	mutate("oidc.client", "element-web", `jsonb_set($1::jsonb, '{claims}', '"email"')`, seeded)
	require.Error(t, h.svc.EnsureProvisioned(ctx), "claims must decode into the typed slice")
	mutate("oidc.client", "element-web", `$1::jsonb`, seeded)
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	var rule string
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT options::text FROM attribute_type WHERE namespace = 'oidc.consent' AND name = 'matrix-device'`).Scan(&rule))
	mutate("oidc.consent", "matrix-device", `$1::jsonb || '{"extra":"offline_access"}'`, rule)
	require.Error(t, h.svc.EnsureProvisioned(ctx), "extra scopes must decode into the typed slice")
	mutate("oidc.consent", "matrix-device", `jsonb_set($1::jsonb, '{device_pattern}', '"("')`, rule)
	require.ErrorIs(t, h.svc.EnsureProvisioned(ctx), domain.ErrInvalid, "invalid grammar")
	mutate("oidc.consent", "matrix-device", `$1::jsonb`, rule)
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	require.Equal(t, 4, h.hydra.creates, "only the valid BFF, Messenger, Element Web and Classic declarations are provisioned")
}

func TestOIDCFailsClosedWhenKratosFails(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	web := h.storedClient("alkemio-web-go")
	h.hydra.logins["L"] = app.HydraLoginRequest{Client: web}
	toKratos := func(cookie string) bool {
		return strings.HasPrefix(h.do(http.MethodGet, "/api/oidc/login?login_challenge=L", cookie, nil).header.Get("Location"), "http://kratos.test/")
	}
	require.True(t, toKratos("stale"), "an unknown session cookie means log in again")
	h.kratos.raw = `{"active":false,"identity":{"id":"` + uuid.NewString() + `"}}`
	require.True(t, toKratos("any"), "an inactive session is no session")
	h.kratos.raw = ""

	gone := uuid.New()
	h.consent("G1", app.HydraConsentRequest{Subject: gone, Client: web, RequestedScope: []string{"openid"}})
	require.Equal(t, "access_denied", h.hydra.rejected["G1"].Error, "a subject without a Kratos identity gets no claims")
	id, _ := h.user("ada@example.test")
	_, err := h.identity.Linked(ctx, id)
	require.NoError(t, err)
	delete(h.kratos.email, id)
	h.consent("G2", app.HydraConsentRequest{Subject: id, Client: web, RequestedScope: []string{"openid"}})
	require.Equal(t, "access_denied", h.hydra.rejected["G2"].Error, "a linked actor whose identity was deleted gets no claims")

	unavailable := func(path string) {
		t.Helper()
		res := h.do(http.MethodGet, path, "x", nil)
		require.Equal(t, http.StatusServiceUnavailable, res.status, path)
		require.Empty(t, res.header.Get("Location"))
	}
	h.kratos.raw = "<html>"
	h.hydra.consents["G3"] = app.HydraConsentRequest{Subject: id, Client: web, RequestedScope: []string{"openid"}}
	h.hydra.consents["G4"] = map[string]any{"subject": "not-a-uuid", "client": web, "requested_scope": []string{"openid"}}
	for _, path := range []string{"/api/oidc/login?login_challenge=L", "/api/oidc/consent?consent_challenge=G3"} {
		unavailable(path)
	}
	require.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=G4", "", nil).status,
		"a consent subject that is not an identity is refused at decode")
	h.kratos.raw, h.kratos.fail = "", http.StatusBadGateway
	unavailable("/api/oidc/login?login_challenge=L")
	h.kratos.srv.Close()
	unavailable("/api/oidc/login?login_challenge=L")
	require.NotContains(t, h.hydra.accepted, "L")
	require.NotContains(t, h.hydra.accepted, "G3")
	require.NotContains(t, h.hydra.accepted, "G4")
}

func TestOIDCFailsClosedOnMalformedInputAndUnavailableDependencies(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	id, _ := h.user("ada@example.test")
	refreshHook := func(idToken map[string]any) int {
		return h.do(http.MethodPost, "/api/oidc/hook", "", map[string]any{"session": map[string]any{"id_token": idToken},
			"request": map[string]any{"client_id": "alkemio-web-go", "grant_types": []string{"refresh_token"},
				"granted_scopes": []string{"openid"}, "granted_audience": []string{"alkemio-web"}}}).status
	}
	require.Equal(t, http.StatusBadRequest, refreshHook(map[string]any{"subject": "not-a-uuid"}), "a hook subject that is not an identity is refused at decode")
	require.Equal(t, http.StatusForbidden, refreshHook(map[string]any{}), "a refresh without a subject is denied")
	require.Equal(t, http.StatusBadRequest, h.do(http.MethodPost, "/api/oidc/hook", "", "not an object").status)
	for name, extra := range map[string]any{
		"claims must be an object": []any{"email"},
		"actor must be a UUID":     map[string]any{app.ClaimActorID: "not-a-uuid"},
		"unrepresentable number":   map[string]any{"auth_time": json.RawMessage(`1e1000`)},
	} {
		t.Run(name, func(t *testing.T) {
			res := h.do(http.MethodPost, "/api/oidc/hook", "", map[string]any{
				"session": map[string]any{"extra": extra, "id_token": map[string]any{"subject": id}},
				"request": map[string]any{"client_id": "alkemio-web-go", "grant_types": []string{"authorization_code"}},
			})
			require.Equal(t, http.StatusBadRequest, res.status, "malformed stored claims cannot pass through a code exchange")
		})
	}
	require.Equal(t, "/login?app_signin=failed", h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=unknown", "", nil).header.Get("Location"))

	_, err := h.pool.Exec(ctx, `UPDATE attribute_type SET options = jsonb_set(options, '{claims}', '["email","phone_number"]')
		WHERE namespace = 'oidc.client' AND name = 'alkemio-web-go'`) // the Synapse client is gone
	require.NoError(t, err)
	h.hydra.consents["U1"] = app.HydraConsentRequest{Subject: id, Client: h.storedClient("alkemio-web-go"), RequestedScope: []string{"openid"}}
	require.Equal(t, http.StatusServiceUnavailable, h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=U1", "", nil).status,
		"an undeclarable claim is never silently dropped")

	garbage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }))
	t.Cleanup(garbage.Close)
	h.svc.Hydra = hydra.NewClient(garbage.URL, garbage.URL)
	for _, path := range []string{"/api/oidc/login?login_challenge=L1", "/api/oidc/logout?logout_challenge=O1"} {
		require.Equal(t, http.StatusServiceUnavailable, h.do(http.MethodGet, path, "", nil).status, path)
	}
	garbage.Close()
	require.Equal(t, http.StatusServiceUnavailable, h.do(http.MethodGet, "/api/oidc/logout?logout_challenge=O1", "", nil).status)
	_, registerErr := h.svc.Register(ctx, elementXRegistration())
	require.Error(t, registerErr)
	require.Error(t, h.svc.EnsureProvisioned(ctx), "an unreachable provider stops startup")
	h.svc.Hydra = hydra.NewClient(h.hydra.srv.URL, h.hydra.srv.URL)

	h.pool.Close()
	h.hydra.consents["D1"] = app.HydraConsentRequest{Subject: id, Client: h.storedClient("alkemio-web-go"), RequestedScope: []string{"openid"}}
	require.Equal(t, http.StatusServiceUnavailable, h.do(http.MethodGet, "/api/oidc/consent?consent_challenge=D1", "", nil).status)
	require.Equal(t, http.StatusInternalServerError, refreshHook(map[string]any{"subject": id}), "the registry is unreadable: no claims decision")
	_, registerErr = h.svc.Register(ctx, elementXRegistration())
	require.Error(t, registerErr)
	require.Empty(t, h.hydra.accepted)
}

func TestOIDCMatrixAuthenticationAndDeviceGrantRevocation(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := h.deviceContext(t.Context())
	id, _ := h.user("ada@example.test")
	res, err := h.identity.Linked(ctx, id)
	require.NoError(t, err)
	dev := devPrefix + "EARPxF4gtM"
	// grant issues a token of the family crid: consent stamped the family's consent request id into its ext.
	grant := func(token string, crid uuid.UUID, client, subject, use string, scopes ...string) {
		doc := map[string]any{"active": true, "sub": subject, "client_id": client, "token_use": use, "scope": strings.Join(scopes, " ")}
		if crid != uuid.Nil {
			doc["ext"] = map[string]any{app.ClaimConsentRequestID: crid.String()}
		}
		h.hydra.tokens[token] = doc
	}
	crid, otherCrid := uuid.New(), uuid.New()
	grant("T1", crid, "element-web", id.String(), "access_token", apiScope, dev, "offline_access")
	p, err := h.svc.Authenticate(ctx, "T1")
	require.NoError(t, err)
	require.Equal(t, app.MatrixPrincipal{RequesterID: res, EffectiveID: res, DeviceID: "EARPxF4gtM", ClientID: "element-web", Subject: id, ConsentRequestID: crid}, *p,
		"the grant to freeze: actor, device, client, provider subject and the family's consent request id")

	grant("refresh", crid, "element-web", id.String(), "refresh_token", apiScope, dev, "offline_access")
	grant("web", uuid.New(), "alkemio-web-go", id.String(), "access_token", "openid", "profile", "email", "offline_access", "alkemio")
	grant("two", uuid.New(), "element-web", id.String(), "access_token", apiScope, dev, devPrefix+"SECOND", "offline_access")
	grant("stranger", uuid.New(), "element-web", uuid.NewString(), "access_token", apiScope, dev, "offline_access")
	grant("curl", uuid.New(), "curl-made", id.String(), "access_token", apiScope, dev, "offline_access")
	grant("unstamped", uuid.Nil, "element-web", id.String(), "access_token", apiScope, dev, "offline_access")
	for name, token := range map[string]string{"unknown token": "nope", "refresh token": "refresh", "not device-bound": "web",
		"two devices": "two", "unlinked subject": "stranger", "undeclared client": "curl", "no consent request id": "unstamped"} {
		_, err := h.svc.Authenticate(ctx, token)
		require.ErrorIs(t, err, app.ErrUnauthenticated, name)
	}

	grant("badsub", uuid.New(), "element-web", "not-a-uuid", "access_token", apiScope, dev, "offline_access")
	_, err = h.svc.Authenticate(ctx, "badsub")
	require.Error(t, err, "a subject that is not a UUID is rejected when the introspection is decoded")

	// Revocation: the durable core/matrix_device grant; its family goes by its
	// consent request id alone on every path.
	devices := h.store.DeviceGrants()
	grantOn := func(crid uuid.UUID, device string) app.DeviceGrant {
		return app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: crid},
			RequesterID: res, EffectiveID: res, Subject: id, DeviceID: device, State: app.DeviceGrantLive}
	}
	grantOf := func(crid uuid.UUID) app.DeviceGrant { return grantOn(crid, "EARPxF4gtM") }
	bind := func(g app.DeviceGrant) { // the row consent claimed and promoted
		_, err := devices.ClaimDeviceGrant(h.deviceContext(ctx), g)
		require.NoError(t, err)
		require.NoError(t, devices.PromoteDeviceGrant(h.deviceContext(ctx), g))
	}
	stateOf := func(g app.DeviceGrant) app.DeviceGrantState {
		row, err := devices.DeviceGrant(h.deviceContext(ctx), g.EffectiveID, g.DeviceID)
		require.NoError(t, err)
		return row.State
	}
	bind(grantOf(crid))
	h.hydra.family(id, uuid.New())
	h.hydra.family(id, uuid.New())
	grant("other", otherCrid, "element-web", id.String(), "access_token", apiScope, devPrefix+"OTHER", "offline_access")
	h.hydra.family(id, otherCrid, "other")
	h.hydra.family(id, crid, "T1", "R1") // second page of the subject's sessions
	grant("R1", crid, "element-web", id.String(), "refresh_token", apiScope, dev, "offline_access")
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "other")
	require.ErrorIs(t, err, app.ErrNotThisDevice, "a live token of another family is refused")
	core, logs := observer.New(zap.ErrorLevel)
	h.svc.Logger = zap.New(core)
	defect := grantOf(crid)
	defect.Subject = uuid.New()
	_, err = h.svc.RevokeDeviceGrant(ctx, defect, "T1")
	require.ErrorIs(t, err, app.ErrNotThisDevice, "this family's live token under another provider subject is refused")
	require.Equal(t, 1, logs.FilterMessageSnippet("stamping defect").Len(), "and reported as a stamping defect")
	h.svc.Logger = zap.NewNop()
	require.Empty(t, h.hydra.deleted, "and nothing is deleted")

	h.hydra.stuck = true
	confirmed, err := h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "T1")
	require.NoError(t, err)
	require.False(t, confirmed, "a live token: an accepted delete is not confirmed while the token still introspects active")
	h.hydra.stuck, h.hydra.deleteErr = false, true
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "T1")
	require.Error(t, err, "a refused delete leaves the fence pending")
	h.hydra.deleteErr, h.hydra.lostAfter = false, true
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "T1")
	require.Error(t, err, "unconfirmable after deleting: still pending")
	h.hydra.lostAfter, h.hydra.lost = false, false
	confirmed, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "T1")
	require.NoError(t, err)
	require.True(t, confirmed, "the retry finds the token inactive, deletes again and confirms by the list, every page")
	require.Equal(t, app.DeviceGrantRevoked, stateOf(grantOf(crid)), "and the confirmation marks the device's row revoked")
	require.Equal(t, false, h.hydra.tokens["R1"]["active"], "the family's refresh grant is dead")
	require.Equal(t, true, h.hydra.tokens["other"]["active"], "another device of the same subject and client is untouched")
	require.True(t, h.hydra.listed(id, otherCrid))
	for _, sent := range h.hydra.deleted {
		require.Equal(t, strings.ReplaceAll(crid.String(), "-", ""), sent, "the family goes to Hydra in its 32-hex form only: the dashed form deletes nothing")
	}

	expired := uuid.New()
	grant("R2", expired, "element-web", id.String(), "refresh_token", apiScope, dev, "offline_access")
	h.hydra.family(id, expired, "E2", "R2")
	bind(grantOn(expired, "EXPIRED"))
	h.hydra.stuck = true
	confirmed, err = h.svc.RevokeDeviceGrant(ctx, grantOn(expired, "EXPIRED"), "E2")
	require.NoError(t, err)
	require.False(t, confirmed, "an inactive token: an accepted delete does not confirm while the family is still listed")
	require.Equal(t, app.DeviceGrantLive, stateOf(grantOn(expired, "EXPIRED")), "an unconfirmed revocation leaves the row live")
	h.hydra.stuck, h.hydra.listErr = false, true
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOn(expired, "EXPIRED"), "E2")
	require.Error(t, err, "an unreadable list leaves the fence pending")
	h.hydra.listErr = false
	confirmed, err = h.svc.RevokeDeviceGrant(ctx, grantOn(expired, "EXPIRED"), "E2")
	require.NoError(t, err)
	require.True(t, confirmed)
	require.Equal(t, app.DeviceGrantRevoked, stateOf(grantOn(expired, "EXPIRED")))
	require.Equal(t, false, h.hydra.tokens["R2"]["active"], "an expired presented token with a live refresh grant ends with the family dead")

	absent := uuid.New()
	grant("R4", absent, "element-web", id.String(), "refresh_token", apiScope, dev, "offline_access")
	h.hydra.family(id, absent, "R4")
	unbound := grantOn(absent, "ABSENT")
	_, err = h.svc.RevokeDeviceGrant(ctx, unbound, "")
	require.ErrorIs(t, err, domain.ErrConflict, "a revocation the device's row cannot record stays pending")
	bind(unbound)
	h.hydra.badLink = true
	_, err = h.svc.RevokeDeviceGrant(ctx, unbound, "")
	require.Error(t, err, "a next link outside the admin API is not followed")
	h.hydra.badLink = false
	confirmed, err = h.svc.RevokeDeviceGrant(ctx, unbound, "")
	require.NoError(t, err)
	require.True(t, confirmed, "with no presented token the family goes by the grant's id and subject")
	require.Equal(t, false, h.hydra.tokens["R4"]["active"])

	live := uuid.New()
	grant("T3", live, "element-web", id.String(), "access_token", apiScope, dev, "offline_access")
	h.hydra.family(id, live, "T3")
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(uuid.New()), "T3")
	require.ErrorIs(t, err, app.ErrNotThisDevice, "a live token of another family of the same device is refused")
	carolID, _ := h.user("carol@example.test")
	carol, err := h.identity.Linked(ctx, carolID)
	require.NoError(t, err)
	actingAs := grantOn(live, "ACTING")
	actingAs.EffectiveID = carol
	bind(actingAs)
	confirmed, err = h.svc.RevokeDeviceGrant(ctx, actingAs, "T3")
	require.NoError(t, err)
	require.True(t, confirmed, "a live token: the family delete followed by inactive introspection confirms; the row's "+
		"effective actor (here one the device acts as) is never re-derived from the token")
	require.Equal(t, app.DeviceGrantRevoked, stateOf(actingAs))
	_, err = h.svc.Authenticate(ctx, "T3")
	require.ErrorIs(t, err, app.ErrUnauthenticated, "the revoked device cannot authenticate")
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "stranger")
	require.ErrorIs(t, err, app.ErrNotThisDevice, "a live token of an unrelated family is refused, not revoked")

	grant("T2", crid, "element-web", id.String(), "access_token", apiScope, dev, "offline_access")
	h.pool.Close()
	_, err = h.svc.Authenticate(ctx, "T2")
	require.Error(t, err)
	require.NotErrorIs(t, err, app.ErrUnauthenticated, "an unreadable registry is a provider failure (503), not a refusal")
	h.hydra.srv.Close()
	_, err = h.svc.Authenticate(ctx, "T1")
	require.Error(t, err)
	require.NotErrorIs(t, err, app.ErrUnauthenticated, "a provider outage is not a refusal (503, not 401)")
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "T1")
	require.Error(t, err)
	_, err = h.svc.RevokeDeviceGrant(ctx, grantOf(crid), "")
	require.Error(t, err, "a provider outage never confirms")
}

// The consent-session list is walked to its end whatever RFC 8288 form Hydra's next link takes; a family listed only
// on page 2 is never missed, so a revocation is never confirmed from page 1 (gate-3 finding B).
func TestHydraConsentSessionsWalkEveryPageWhateverTheLinkForm(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fh := newFakeHydra(t)
	client := hydra.NewClient(fh.srv.URL, fh.srv.URL)
	subject, onPageTwo := uuid.New(), uuid.New()
	fh.family(subject, uuid.New())
	fh.family(subject, uuid.New())
	fh.family(subject, onPageTwo)
	for _, style := range []string{"", "params", "unquoted", "multi"} {
		fh.linkStyle = style
		ids, err := client.ConsentSessions(ctx, subject)
		require.NoError(t, err, style)
		require.Contains(t, ids, onPageTwo, "next link form %q is followed to page 2", style)
	}
	for _, style := range []string{"malformed", "loop"} {
		fh.linkStyle = style
		_, err := client.ConsentSessions(ctx, subject)
		require.Error(t, err, "a %s next link fails the walk instead of ending it at page 1", style)
		require.NotErrorIs(t, err, context.DeadlineExceeded, "the %s parser or paging guard must refuse before the deadline", style)
	}
}

func TestHydraConsentSessionsNeverReturnsAPartialListForMalformedLinks(t *testing.T) {
	const next = "/admin/oauth2/auth/sessions/consent?page_token=second"
	for name, tc := range map[string]struct {
		links []string
		valid bool
	}{
		"comma separated":   {[]string{`</admin/previous>; rel=previous, <` + next + `>; rel=next`}, true},
		"valueless flags":   {[]string{`</admin/previous>; anchor`, `<` + next + `>; anchor; rel=next`}, true},
		"missing separator": {links: []string{`<` + next + `> rel=next`}},
		"empty parameter":   {links: []string{`<` + next + `>; =next`}},
		"unclosed quote":    {links: []string{`<` + next + `>; rel="next`}},
		"dangling escape":   {links: []string{`<` + next + `>; title="more\`}},
	} {
		t.Run(name, func(t *testing.T) {
			first, second := uuid.New(), uuid.New()
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				id := second
				if r.URL.Query().Get("page_token") == "" {
					id = first
					for _, link := range tc.links {
						w.Header().Add("Link", link)
					}
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{{"consent_request": map[string]any{"consent_request_id": id}}})
			}))
			t.Cleanup(srv.Close)
			ids, err := hydra.NewClient(srv.URL, srv.URL).ConsentSessions(context.Background(), uuid.New())
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, []uuid.UUID{first, second}, ids)
				require.Equal(t, 2, requests)
			} else {
				require.ErrorContains(t, err, "malformed Link header")
				require.Nil(t, ids, "a partial list cannot confirm a family absent")
				require.Equal(t, 1, requests)
			}
		})
	}
}

func TestOIDCMatrixAuthMetadataServiceVerifiesTheIssuerDocument(t *testing.T) {
	h := newOIDCHarness(t)
	h.svc.Issuer, h.svc.RegisterURL = "https://hydra.test/", "http://core.test/api/oidc/register"
	issuer := "https://hydra.test/"
	issuerDoc := func() map[string]any {
		return map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "oauth2/auth",
			"token_endpoint": issuer + "oauth2/token", "revocation_endpoint": issuer + "oauth2/revoke",
			"response_types_supported": []string{"code", "id_token"}, "response_modes_supported": []string{"query", "fragment", "form_post"},
			"grant_types_supported":            []string{"authorization_code", "implicit", "refresh_token"},
			"code_challenge_methods_supported": []string{"plain", "S256"}, "subject_types_supported": []string{"public"}}
	}
	h.hydra.discovery = issuerDoc()
	md, err := h.svc.AuthMetadata(t.Context())
	require.NoError(t, err)
	require.Equal(t, "http://core.test/api/oidc/register", md["registration_endpoint"], "the mounted registration broker endpoint")
	require.Equal(t, "https://hydra.test/oauth2/auth", md["authorization_endpoint"])
	require.Equal(t, []any{"plain", "S256"}, md["code_challenge_methods_supported"])
	require.NotContains(t, md, "subject_types_supported", "only the fields Matrix clients read")

	stable := h.do(http.MethodGet, "/_matrix/client/v1/auth_metadata", "", nil)
	unstable := h.do(http.MethodGet, "/_matrix/client/unstable/org.matrix.msc2965/auth_metadata", "", nil)
	require.Equal(t, http.StatusOK, stable.status)
	require.Equal(t, http.StatusOK, unstable.status)
	require.JSONEq(t, string(stable.body), string(unstable.body))

	for name, mutate := range map[string]func(map[string]any){
		"another issuer":     func(d map[string]any) { d["issuer"] = "https://evil.test/" },
		"no S256":            func(d map[string]any) { d["code_challenge_methods_supported"] = []string{"plain"} },
		"no fragment mode":   func(d map[string]any) { d["response_modes_supported"] = []string{"query"} },
		"no revocation":      func(d map[string]any) { delete(d, "revocation_endpoint") },
		"issuer unavailable": nil,
	} {
		h.hydra.mu.Lock()
		h.hydra.discovery = nil
		if mutate != nil {
			h.hydra.discovery = issuerDoc()
			mutate(h.hydra.discovery)
		}
		h.hydra.mu.Unlock()
		md, err := h.svc.AuthMetadata(t.Context())
		require.Error(t, err, name)
		require.Nil(t, md, "never a partial document")
	}
	garbage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }))
	t.Cleanup(garbage.Close)
	h.svc.Hydra = hydra.NewClient(garbage.URL, garbage.URL)
	md, err = h.svc.AuthMetadata(t.Context())
	require.Error(t, err, "an unreadable document")
	require.Nil(t, md)
	garbage.Close()
	md, err = h.svc.AuthMetadata(t.Context())
	require.Error(t, err, "an unreachable issuer")
	require.Nil(t, md)
}
