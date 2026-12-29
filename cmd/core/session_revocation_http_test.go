package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCoreRevokesSignedInCredentialsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	runtimeStartupWithCapture(t, false, true)
}

func assertCoreCredentialRevocation(t *testing.T, pool *pgxpool.Pool, kratos *testkit.KratosCaptureFixture, core, private, issuer, admin string) {
	t.Helper()
	ctx := t.Context()
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	cfg, err := config.LoadCore()
	require.NoError(t, err)
	rdb := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	key := devtoken.DecodeKey(cfg.Identity.Session.SigningKey)
	cookies := &middleware.SessionConfig{CookieName: cfg.Identity.Session.CookieName, Key: key}
	store := redisadapter.NewStore(rdb, time.Hour, time.Hour)
	gateway := runtimeStartupGateway(t, core, "http://"+private, core, kratos.PublicURL, cookies.CookieName)
	kratosID, kratosToken := newRevocationIdentity(t, client, kratos)
	var actor uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, pool.QueryRow(ctx, `SELECT actor_id FROM identity_binding
 WHERE provider='kratos' AND external_id=$1 AND state='bound'`, kratosID.String()).Scan(&actor))
	}, 15*time.Second, 100*time.Millisecond)
	provider := hydra.NewClient(admin, issuer)
	first := runtimeStartupSignIn(t, core, provider, cookies, actor, kratosID)
	second := runtimeStartupSignIn(t, core, provider, cookies, actor, kratosID)
	third := runtimeStartupSignIn(t, core, provider, cookies, actor, kratosID)
	firstSID, valid := middleware.VerifySessionCookie(first.Value, key)
	require.True(t, valid)
	secondSID, valid := middleware.VerifySessionCookie(second.Value, key)
	require.True(t, valid)
	thirdSID, valid := middleware.VerifySessionCookie(third.Value, key)
	require.True(t, valid)
	for _, cookie := range []*http.Cookie{first, second, third} {
		revocationRequest(t, client, http.MethodGet, core+"/api/auth/oidc/refresh", "", nil, cookie, http.StatusNoContent, nil)
	}
	firstGrant, err := store.Get(ctx, firstSID)
	require.NoError(t, err)
	secondGrant, err := store.Get(ctx, secondSID)
	require.NoError(t, err)
	thirdGrant, err := store.Get(ctx, thirdSID)
	require.NoError(t, err)
	require.NotEmpty(t, thirdGrant.RefreshToken)
	require.True(t, firstGrant.RefreshToken != "" && secondGrant.RefreshToken != "" && firstGrant.RefreshToken != secondGrant.RefreshToken)
	assertRefreshRevoked := func(token string) {
		t.Helper()
		form := url.Values{"grant_type": {"refresh_token"}, "client_id": {cfg.Identity.OIDC.ClientID}, "refresh_token": {token}}
		var answer struct{ Error string }
		revocationRequest(t, client, http.MethodPost, issuer+"/oauth2/token", form.Encode(),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, nil, http.StatusBadRequest, &answer)
		require.Equal(t, "invalid_grant", answer.Error)
	}

	revocationRequest(t, client, http.MethodGet, core+"/api/auth/oidc/logout", "", nil, first, http.StatusFound, nil)
	revocationRequest(t, client, http.MethodGet, core+"/api/auth/oidc/refresh", "", nil, first, http.StatusUnauthorized, nil)
	assertRefreshRevoked(firstGrant.RefreshToken)
	revocationRequest(t, client, http.MethodGet, core+"/api/auth/oidc/id-token-hint", "", nil, second, http.StatusOK, nil)

	matrix := gateway + "/_matrix/client/v3/account/whoami"
	// The browser is on the platform's address, Core's own here; the edge names it to Core, which admits it there (#327).
	matrixHeaders := map[string]string{"X-Alkemio-Client": "web", "Host": strings.TrimPrefix(core, "http://")}
	revocationRequest(t, client, http.MethodGet, matrix, "", matrixHeaders, second, http.StatusOK, nil)

	graphql := gateway + "/graphql"
	input := map[string]any{"actor": actor, "name": "Session revocation witness", "scopes": []string{"read"}}
	mintBody, err := json.Marshal(map[string]any{"query": mintFixtureKey, "variables": map[string]any{"input": input}})
	require.NoError(t, err)
	var minted struct {
		Data   fixtureMCPKey
		Errors []json.RawMessage
	}
	revocationRequest(t, client, http.MethodPost, graphql, string(mintBody), nil, second, http.StatusOK, &minted)
	require.Empty(t, minted.Errors)
	require.NotEmpty(t, minted.Data.MintAPIKey.Plaintext)
	mcpHeaders := map[string]string{"Accept": "application/json, text/event-stream", "X-MCP-API-Key": minted.Data.MintAPIKey.Plaintext}
	const list = `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`
	revocationRequest(t, client, http.MethodPost, core+httpadapter.MCPRoute, list, mcpHeaders, nil, http.StatusOK, nil)
	kratosHeaders := map[string]string{"X-Session-Token": kratosToken}
	revocationRequest(t, client, http.MethodGet, kratos.PublicURL+"/sessions/whoami", "", kratosHeaders, nil, http.StatusOK, nil)

	park, err := json.Marshal(map[string]any{"query": `mutation($id:UUID!){parkActor(id:$id,mode:SCRUB){id mode}}`, "variables": map[string]any{"id": actor}})
	require.NoError(t, err)
	var parked struct {
		Data   struct{ ParkActor struct{ Mode string } }
		Errors []json.RawMessage
	}
	revocationRequest(t, client, http.MethodPost, graphql, string(park), nil, second, http.StatusOK, &parked)
	require.Empty(t, parked.Errors)
	require.Equal(t, "SCRUB", parked.Data.ParkActor.Mode)
	// This audit is completed by the outbox consumer after all provider effects.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var done bool
		queryErr := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM audit_entry
 WHERE subject_id=$1 AND category='actor_parked' AND outcome='completed')`, actor).Scan(&done)
		assert.NoError(c, queryErr)
		assert.True(c, done)
	}, 20*time.Second, 100*time.Millisecond)
	for _, cookie := range []*http.Cookie{second, third} {
		revocationRequest(t, client, http.MethodGet, core+"/api/auth/oidc/refresh", "", nil, cookie, http.StatusUnauthorized, nil)
	}
	revocationRequest(t, client, http.MethodPost, graphql, `{"query":"{viewer {id}}"}`, nil, second, http.StatusUnauthorized, nil)
	revocationRequest(t, client, http.MethodGet, matrix, "", matrixHeaders, second, http.StatusUnauthorized, nil)
	revocationRequest(t, client, http.MethodGet, kratos.PublicURL+"/sessions/whoami", "", kratosHeaders, nil, http.StatusUnauthorized, nil)
	revocationRequest(t, client, http.MethodPost, core+httpadapter.MCPRoute, list, mcpHeaders, nil, http.StatusUnauthorized, nil)
	assertRefreshRevoked(secondGrant.RefreshToken)
	assertRefreshRevoked(thirdGrant.RefreshToken)
}

func newRevocationIdentity(t *testing.T, client *http.Client, kratos *testkit.KratosCaptureFixture) (uuid.UUID, string) {
	t.Helper()
	const email, password = "revocation-user@example.test", "synthetic revocation witness password"
	var subject struct{ ID uuid.UUID }
	create := fmt.Sprintf(`{"schema_id":"default","traits":{"email":%q,"accepted_terms":true,"name":{"first":"Revocation","last":"User"}},
 "credentials":{"password":{"config":{"password":%q}}},"verifiable_addresses":[{"value":%[1]q,"via":"email","verified":true,"status":"completed"}]}`, email, password)
	revocationRequest(t, client, http.MethodPost, kratos.AdminURL+"/admin/identities", create, nil, nil, http.StatusCreated, &subject)
	var flow struct{ ID uuid.UUID }
	revocationRequest(t, client, http.MethodGet, kratos.PublicURL+"/self-service/login/api", "", nil, nil, http.StatusOK, &flow)
	var login struct {
		Token string `json:"session_token"`
	}
	payload := fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, password)
	revocationRequest(t, client, http.MethodPost, kratos.PublicURL+"/self-service/login?flow="+flow.ID.String(), payload, nil, nil, http.StatusOK, &login)
	require.NotEmpty(t, login.Token)
	return subject.ID, login.Token
}

func revocationRequest(t *testing.T, client *http.Client, method, endpoint, body string, headers map[string]string, cookie *http.Cookie, status int, result any) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	request.Host = cmp.Or(request.Header.Get("Host"), request.Host) // net/http sends Request.Host, never a Host header
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, status, response.StatusCode, "%s %s", method, request.URL.Path)
	if result != nil {
		require.NoError(t, json.NewDecoder(response.Body).Decode(result))
	}
}
