package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/session"
)

func TestSecondFactorCoverageOnMountedGatewayAndStatus(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	ctx := t.Context()
	subject := uuid.New()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`, f.outsider, subject.String())
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin'),($2,platform_id(),'feature-beta-tester')`, f.admin, f.outsider)
	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	cookies := &middleware.SessionConfig{Store: redisadapter.NewStore(redis, time.Hour, time.Hour),
		CookieName: "alkemio_second_factor", Key: []byte(strings.Repeat("m", 32)), IdleTTL: time.Hour}
	issue := func(aal2 bool, ways *int) *http.Cookie {
		t.Helper()
		now := time.Now()
		sid, err := cookies.Store.Create(ctx, &session.Session{ActorID: f.outsider, Sub: subject, CreatedAt: now.Unix(),
			AAL2: aal2, SecondFactorWays: ways, IDToken: "fixture-id-token",
			AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ExpiresAt: now.Add(time.Hour).Unix()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cookies.Store.Destroy(context.WithoutCancel(ctx), sid, "test-complete")) })
		return cookies.SessionCookie(middleware.SignSession(sid, cookies.Key), 3600)
	}
	minimal := issue(false, new(int))
	compliant := issue(true, nil)
	oneWay := issue(true, new(1))
	router := chi.NewRouter()
	issuer, _, _ := runtimeStartupHydra(t, "http://localhost:3000", false)
	err := httpadapter.Routes(ctx, router, httpadapter.Deps{
		Session: cookies, Logger: zap.NewNop(), PreAuthKey: strings.Repeat("bc", 32), AbsoluteTTL: time.Hour,
		OIDC:               config.OIDC{IssuerURL: issuer + "/", ClientID: "alkemio-web-go", RedirectURI: "http://localhost:3000/api/auth/oidc/callback", HTTPTimeout: 5 * time.Second},
		SecondFactorWays:   func(context.Context, uuid.UUID) (int, error) { return 0, nil },
		SecondFactorStatus: (&app.ActorResolver{Actors: f.store}).SecondFactorRequirement,
		WakeActorSyncs:     f.store.WakeActorSyncs,
	})
	require.NoError(t, err)
	auth := buildAuthConfig(ctx, &config.Config{}, f.store, cookies)
	forward := middleware.ForwardAuth(auth, zaptest.NewLogger(t))
	graphql := middleware.ForwardedActor(f.served)
	query := func(cookie *http.Cookie, selection string, status int, sends int) *httptest.ResponseRecorder {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		request := httptest.NewRequestWithContext(context.WithValue(ctx, postPageTraceKey{}, trace), http.MethodPost, "/graphql",
			strings.NewReader(fmt.Sprintf(`{"query":%q}`, selection)))
		request.Header.Set("Content-Type", "application/json")
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		forward.ServeHTTP(response, request)
		if response.Code == http.StatusNoContent {
			request.Header.Set(middleware.ForwardedActorHeader, response.Header().Get(middleware.ForwardedActorHeader))
			response = httptest.NewRecorder()
			graphql.ServeHTTP(response, request)
		}
		require.Equal(t, status, response.Code, response.Body.String())
		require.Equal(t, sends, trace.statements["ReadActorAdmission"].Calls,
			"one admission statement plus the explicitly selected status read")
		return response
	}
	probe := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/oidc/id-token-hint", nil)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	status := func(cookie *http.Cookie, required bool) {
		t.Helper()
		response := probe(cookie)
		require.Equal(t, http.StatusOK, response.Code)
		require.Empty(t, response.Result().Cookies())
		var state struct {
			Required bool   `json:"second_factor_required"`
			IDToken  string `json:"id_token"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &state))
		require.Equal(t, "fixture-id-token", state.IDToken)
		require.Equal(t, required, state.Required)
	}
	setting := func(owner uuid.UUID, name string, value string) {
		t.Helper()
		exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,$3::jsonb,$4 FROM attribute_type WHERE namespace='core' AND name=$2
 ON CONFLICT (entity_id,attribute_type_id) DO UPDATE SET value=entity_attribute.value||EXCLUDED.value`, owner, name, value, f.admin)
	}
	assertRequirement := func(response *httptest.ResponseRecorder, data string) {
		t.Helper()
		var reply struct {
			Data   json.RawMessage
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply))
		require.Empty(t, reply.Errors)
		require.JSONEq(t, data, string(reply.Data))
	}
	const plain = `{viewer{id}}`
	const selected = `{viewer{secondFactorRequirement{covered deadline satisfied secondWayNeeded}}}`
	query(minimal, plain, http.StatusOK, 1)
	status(minimal, false)
	setting(entity.PlatformID, "platform_settings", `{"security":{"second_factor_required_for_platform_roles":true}}`)
	query(minimal, plain, http.StatusOK, 1) // Another person's platform role and the requester's feature role do not cover the requester.
	status(minimal, false)
	exec(`UPDATE attribute_type SET options=jsonb_set(options,'{second_factor_roles}',options->'second_factor_roles'||'["feature-beta-tester"]')
 WHERE namespace='core' AND name='platform_settings'`)
	query(minimal, plain, http.StatusForbidden, 1)
	status(minimal, true)
	exec(`UPDATE attribute_type SET options=jsonb_set(options,'{second_factor_roles}',(options->'second_factor_roles')-'feature-beta-tester')
 WHERE namespace='core' AND name='platform_settings'`)
	query(minimal, plain, http.StatusOK, 1)
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.outsider)
	denied := query(minimal, plain, http.StatusForbidden, 1)
	require.Contains(t, denied.Body.String(), `"code":"SECOND_FACTOR_REQUIRED"`)
	require.Empty(t, denied.Result().Cookies())
	noOperation := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("an operation ran without the required second factor")
	})
	bearerAuth := auth
	bearerAuth.Bearer = gatewayBearer{claims: middleware.BearerIdentity{
		ActorID: f.outsider, KratosID: subject, IssuedAt: new(time.Now()),
	}}
	bearer := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", nil)
	bearer.Header.Set("Authorization", "Bearer verified-fixture")
	refusedBearer := httptest.NewRecorder()
	middleware.Auth(bearerAuth, zap.NewNop(), noOperation).ServeHTTP(refusedBearer, bearer)
	require.Equal(t, http.StatusForbidden, refusedBearer.Code)
	require.Contains(t, refusedBearer.Body.String(), `"code":"SECOND_FACTOR_REQUIRED"`)

	exchange := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.OfferExchangeRoute,
		strings.NewReader(`{"token":"fixture"}`))
	exchange.Header.Set("Content-Type", "application/json")
	exchange.AddCookie(minimal)
	refusedOffer := httptest.NewRecorder()
	httpadapter.OfferExchangeHandler(&app.OfferService{}, auth, zap.NewNop()).ServeHTTP(refusedOffer, exchange)
	require.Equal(t, http.StatusForbidden, refusedOffer.Code)
	require.Contains(t, refusedOffer.Body.String(), `"error":"second_factor_required"`)
	require.Empty(t, refusedOffer.Result().Cookies())

	matrix, err := matrixclient.NewGateway(&matrixclient.SessionAuth{Resolver: middleware.NewSessionResolver(auth)}, nil, "https://platform.test", noHubOrigins{})
	require.NoError(t, err)
	matrixRequest := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
	matrixRequest.AddCookie(minimal)
	refusedMatrix := httptest.NewRecorder()
	matrix.Admit(noOperation, false).ServeHTTP(refusedMatrix, matrixRequest)
	require.Equal(t, http.StatusUnauthorized, refusedMatrix.Code)
	require.Contains(t, refusedMatrix.Body.String(), `"errcode":"M_UNKNOWN_TOKEN"`)
	status(minimal, true)
	status(oneWay, true)
	status(compliant, false)
	query(compliant, plain, http.StatusOK, 1)
	covered := query(compliant, selected, http.StatusOK, 2)
	assertRequirement(covered, `{"viewer":{"secondFactorRequirement":{"covered":true,"deadline":"1970-01-15T00:00:00Z","satisfied":true,"secondWayNeeded":false}}}`)
	for _, off := range []string{`{"security":null}`, `{"security":{"second_factor_required_for_platform_roles":null}}`} {
		setting(entity.PlatformID, "platform_settings", off)
		query(minimal, plain, http.StatusOK, 1)
		status(minimal, false)
	}
	for _, malformed := range []string{`{"security":17}`, `{"security":{"second_factor_required_for_platform_roles":"true"}}`} {
		setting(entity.PlatformID, "platform_settings", malformed)
		refused := query(minimal, plain, http.StatusServiceUnavailable, 1)
		require.Contains(t, refused.Body.String(), `"code":"SESSION_STORE_UNAVAILABLE"`)
		require.Empty(t, refused.Result().Cookies())
		response := probe(minimal)
		require.Equal(t, http.StatusServiceUnavailable, response.Code)
		require.Empty(t, response.Result().Cookies())
		query(compliant, plain, http.StatusOK, 1)
	}
	setting(entity.PlatformID, "platform_settings", `{"security":{"second_factor_required_for_platform_roles":true}}`)
	exec(`UPDATE credential SET expires_at=now()-interval '1 minute' WHERE actor_id=$1 AND role::text='users-admin'`, f.outsider)
	query(minimal, plain, http.StatusOK, 1)
	status(minimal, false)

	var organization uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Coverage organization',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, f.admin).Scan(&organization))
	setting(organization, "org_settings", `{"security":{"second_factor_required":true,"second_factor_required_since":"2026-01-01T00:00:00Z"}}`)
	for _, role := range []string{"owner", "admin", "associate"} {
		exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3)`, f.outsider, organization, role)
		query(minimal, plain, http.StatusForbidden, 1)
		status(minimal, true)
		exec(`DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text=$3`, f.outsider, organization, role)
	}
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin'),($1,$2,'associate')`, f.outsider, organization)
	query(minimal, plain, http.StatusForbidden, 1)
	rules, err := f.store.ReadSecondFactorSettings(ctx, f.outsider)
	require.NoError(t, err)
	require.Len(t, rules, 1, "two covered roles hit one organization setting")
	exec(`DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.outsider, organization)
	status(oneWay, false)
	uncovered := query(oneWay, selected, http.StatusOK, 2)
	assertRequirement(uncovered, `{"viewer":{"secondFactorRequirement":{"covered":false,"deadline":null,"satisfied":true,"secondWayNeeded":true}}}`)

	exec(`UPDATE identity_binding SET sessions_not_before=now()+interval '1 minute' WHERE actor_id=$1`, f.outsider)
	stale := probe(minimal)
	require.Equal(t, http.StatusUnauthorized, stale.Code)
	require.Len(t, stale.Result().Cookies(), 1)
	require.Negative(t, stale.Result().Cookies()[0].MaxAge)
	exec(`UPDATE identity_binding SET sessions_not_before=NULL WHERE actor_id=$1`, f.outsider)
	f.serving.Close()
	outage := probe(minimal)
	require.Equal(t, http.StatusServiceUnavailable, outage.Code)
	require.Equal(t, middleware.SessionRetryAfter, outage.Header().Get("Retry-After"))
	require.Empty(t, outage.Result().Cookies())
}
