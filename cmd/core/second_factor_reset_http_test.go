package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestSecondFactorResetCutsEverySignInOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	ctx := t.Context()
	memberID, unaffectedID := uuid.New(), uuid.New()
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES
 ($1,'kratos',$2,'bound',now()),($3,'kratos',$4,'bound',now())`, f.member, memberID.String(), f.outsider, unaffectedID.String())
	require.NoError(t, err)
	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	require.NoError(t, redis.Ping(ctx).Err())
	cookies := &middleware.SessionConfig{Store: redisadapter.NewStore(redis, time.Hour, time.Hour),
		CookieName: "id1-factor-reset", Key: []byte(strings.Repeat("x", 32)), IdleTTL: time.Hour}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	const issuer, audience, platformClient = "https://hydra.example.test/", "alkemio-web", "alkemio-web-core"
	cfg := &config.Config{}
	cfg.Identity.OIDC.ClientID = platformClient
	authConfig := buildAuthConfig(ctx, cfg, f.store, cookies)
	authConfig.Bearer = middleware.NewHydraBearer(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, []string{audience})
	gateway := middleware.ForwardAuth(authConfig, zap.NewNop())
	issued := time.Now().UTC().Truncate(time.Second)
	before := issued.Add(-time.Hour)
	cookie := func(actor, identity uuid.UUID, authenticated time.Time) *http.Cookie {
		t.Helper()
		sid, err := cookies.Store.Create(ctx, &session.Session{ActorID: actor, Sub: identity, CreatedAt: issued.Unix(),
			AuthenticatedAt: authenticated.Unix(), ClientID: platformClient,
			ExpiresAt: issued.Add(time.Hour).Unix(), AbsoluteExpiresAt: issued.Add(time.Hour).Unix()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cookies.Store.Destroy(context.WithoutCancel(ctx), sid, "test-complete")) })
		return cookies.SessionCookie(middleware.SignSession(sid, cookies.Key), 3600)
	}
	bearer := func(actor, identity uuid.UUID, clientID string, authenticated time.Time) string {
		t.Helper()
		token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": issuer, "aud": audience, "sub": identity.String(), "client_id": clientID,
			"alkemio_actor_id": actor, "iat": issued.Unix(), "exp": issued.Add(time.Hour).Unix(),
			"ext": map[string]any{app.ClaimAuthenticatedAt: authenticated.Unix()},
		}).SignedString(key)
		require.NoError(t, err)
		return token
	}
	admit := func(bearerToken string, cookie *http.Cookie, status int) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, gatewayAppAuth, nil)
		if bearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		gateway.ServeHTTP(res, req)
		require.Equal(t, status, res.Code, res.Body.String())
	}
	oldCookie := cookie(f.member, memberID, before)
	oldPlatform := bearer(f.member, memberID, platformClient, before)
	oldExternal := bearer(f.member, memberID, "third-party-fixture", before)
	platformWithoutProof := bearer(f.member, memberID, platformClient, time.Time{})
	grant := &resetMatrixGrant{}
	matrix, err := matrixclient.NewGateway(&matrixclient.SessionAuth{Resolver: middleware.NewSessionResolver(authConfig)},
		&matrixclient.Auth{Provider: grant, Grants: grant, Resolve: authConfig.Resolve, Logger: zap.NewNop()}, "https://platform.test", noHubOrigins{})
	require.NoError(t, err)
	matrixAdmit := func(actor, identity uuid.UUID, signedIn time.Time, status int) {
		t.Helper()
		grant.principal = app.MatrixPrincipal{RequesterID: actor, EffectiveID: actor, DeviceID: "DEVICE", ClientID: "element-web",
			Subject: identity, ConsentRequestID: uuid.New(), AuthenticatedAt: signedIn.Unix()}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
		req.Header.Set("Authorization", "Bearer matrix-fixture")
		res := httptest.NewRecorder()
		matrix.Admit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), false).ServeHTTP(res, req)
		require.Equal(t, status, res.Code, res.Body.String())
	}
	admit("", oldCookie, http.StatusNoContent)
	admit(oldPlatform, nil, http.StatusNoContent)
	admit(platformWithoutProof, nil, http.StatusNoContent)
	admit(oldExternal, nil, http.StatusNoContent)
	matrixAdmit(f.member, memberID, before, http.StatusNoContent)

	operator := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	var cutoff time.Time
	require.NoError(t, f.store.WithIdentityWrite(operator, f.member, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		cutoff, err = tx.CutoffPlatformSessions(ctx, memberID)
		return err
	}))
	require.False(t, cutoff.IsZero())
	admit("", oldCookie, http.StatusUnauthorized)
	admit(oldPlatform, nil, http.StatusUnauthorized)
	admit(platformWithoutProof, nil, http.StatusUnauthorized)
	admit(bearer(f.member, memberID, platformClient, cutoff.Truncate(time.Second)), nil, http.StatusUnauthorized)
	admit(oldExternal, nil, http.StatusUnauthorized)
	admit("", cookie(f.outsider, unaffectedID, before), http.StatusNoContent)
	admit(bearer(f.outsider, unaffectedID, platformClient, before), nil, http.StatusNoContent)
	fresh := cutoff.Truncate(time.Second).Add(time.Second)
	admit("", cookie(f.member, memberID, fresh), http.StatusNoContent)
	admit(bearer(f.member, memberID, platformClient, fresh), nil, http.StatusNoContent)
	admit(bearer(f.member, memberID, "third-party-fixture", fresh), nil, http.StatusNoContent)
	matrixAdmit(f.member, memberID, before, http.StatusUnauthorized)
	matrixAdmit(f.member, memberID, fresh, http.StatusNoContent)

	// A restored account keeps its parking cutoff; a Matrix grant from after it is admitted, an older one is not.
	_, err = f.pool.Exec(ctx, `UPDATE identity_binding SET sessions_not_before=$2 WHERE actor_id=$1`, f.outsider, issued.Add(-30*time.Minute))
	require.NoError(t, err)
	matrixAdmit(f.outsider, unaffectedID, issued.Add(-time.Minute), http.StatusNoContent)
	matrixAdmit(f.outsider, unaffectedID, before, http.StatusUnauthorized)
}

// resetMatrixGrant is the provider's answer for one live Matrix device grant.
type resetMatrixGrant struct{ principal app.MatrixPrincipal }

func (g *resetMatrixGrant) Authenticate(context.Context, string) (*app.MatrixPrincipal, error) {
	p := g.principal
	return &p, nil
}

func (g *resetMatrixGrant) DeviceGrant(context.Context, uuid.UUID, string) (*app.DeviceGrant, error) {
	p := g.principal
	return &app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID},
		RequesterID: p.RequesterID, EffectiveID: p.EffectiveID, Subject: p.Subject, DeviceID: p.DeviceID, State: app.DeviceGrantLive}, nil
}

func TestSupportFactorResetPersistsCutoffAuditAndNotice(t *testing.T) {
	// Serial: starts its own service containers.
	f := newDocumentFixture(t)
	provider := testkit.KratosCapture(t)
	ctx := t.Context()
	httpClient := &http.Client{Timeout: 5 * time.Second}
	const email, password = "factor-command@example.test", "synthetic reset command password"
	do := func(method, url, payload, sessionToken string, status int, result any) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(payload))
		require.NoError(t, err)
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Content-Type", "application/json")
		if sessionToken != "" {
			request.Header.Set("X-Session-Token", sessionToken)
		}
		response, err := httpClient.Do(request)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.Equal(t, status, response.StatusCode)
		if result != nil {
			require.NoError(t, json.NewDecoder(response.Body).Decode(result))
		}
	}
	var member struct{ ID uuid.UUID }
	do(http.MethodPost, provider.AdminURL+"/admin/identities", fmt.Sprintf(`{"schema_id":"default",
 "traits":{"email":%q,"accepted_terms":true,"name":{"first":"Command","last":"Fixture"}},
 "credentials":{"password":{"config":{"password":%q}}}}`, email, password), "", http.StatusCreated, &member)
	signIn := func() string {
		t.Helper()
		var flow struct{ ID uuid.UUID }
		do(http.MethodGet, provider.PublicURL+"/self-service/login/api", "", "", http.StatusOK, &flow)
		var login struct {
			Token string `json:"session_token"`
		}
		do(http.MethodPost, provider.PublicURL+"/self-service/login?flow="+flow.ID.String(),
			fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, password), "", http.StatusOK, &login)
		require.NotEmpty(t, login.Token)
		return login.Token
	}
	sessions := []string{signIn(), signIn()}
	require.NotEqual(t, sessions[0], sessions[1])
	_, err := provider.Owner.Exec(ctx, `INSERT INTO identity_credentials(id,identity_id,identity_credential_type_id,config,created_at,updated_at,nid)
 SELECT uuidv7(), i.id, t.id, '{}'::jsonb, now(), now(), i.nid
 FROM identities i CROSS JOIN identity_credential_types t WHERE i.id=$1 AND t.name='totp'`, member.ID)
	require.NoError(t, err)
	// The factor predates the capture: a notice of its setup would be told as a change of its own.
	_, err = provider.Owner.Exec(ctx, `DELETE FROM kratos_outbox WHERE identity_id=$1`, member.ID)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.member, member.ID.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, f.admin)
	require.NoError(t, err)

	const origin = "http://localhost:3000"
	issuer, admin, _ := runtimeStartupHydra(t, origin, false)
	hydraAdmin := hydra.NewClient(admin, issuer)
	redirectURI := origin + "/callback"
	_, err = hydraAdmin.CreateClient(ctx, &app.HydraClient{
		ClientID: "reset-fixture", ClientSecret: uuid.NewString(), Scope: "openid",
		RedirectURIs: []string{redirectURI}, GrantTypes: []string{"authorization_code"}, ResponseTypes: []string{"code"},
	})
	require.NoError(t, err)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	redirect := func(target string) *url.URL {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		require.NoError(t, err)
		resp, err := browser.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		location, err := resp.Location()
		require.NoError(t, err)
		return location
	}
	authorize := func() string {
		t.Helper()
		params := url.Values{"client_id": {"reset-fixture"}, "redirect_uri": {redirectURI}, "response_type": {"code"}, "scope": {"openid"}, "state": {uuid.NewString()}}
		challenge := redirect(issuer + "/oauth2/auth?" + params.Encode()).Query().Get("login_challenge")
		require.NotEmpty(t, challenge)
		return challenge
	}
	accepted, err := hydraAdmin.AcceptLogin(ctx, authorize(), app.HydraLoginAccept{Subject: member.ID, Remember: true, RememberFor: 3600})
	require.NoError(t, err)
	require.NotEmpty(t, redirect(accepted).Query().Get("consent_challenge"))
	login, err := hydraAdmin.LoginRequest(ctx, authorize())
	require.NoError(t, err)
	require.True(t, login.Skip)

	// The capture tells the person of the reset, from its one Kratos change.
	core, err := coreServiceActor(ctx, f.store)
	require.NoError(t, err)
	capture, err := openIdentityCapture(ctx, config.IdentityCapture{DatabaseURL: provider.CaptureDSN, PollInterval: 25 * time.Millisecond}, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { capture.close(ctx, 5*time.Second, zap.NewNop()) })
	require.NoError(t, capture.initialize(ctx, f.store, kratos.NewClient(provider.AdminURL, provider.PublicURL), core, 5*time.Second,
		zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel))))
	workerContext, stopWorker := context.WithCancel(ctx)
	worker := make(chan error, 1)
	go func() { worker <- capture.service.Run(workerContext, capture.config.PollInterval); close(worker) }()
	t.Cleanup(func() { // before the source closes
		stopWorker()
		for range worker {
		}
	})
	notices := func() (positions []time.Time) {
		t.Helper()
		require.Eventually(t, func() bool {
			var pending int
			err := provider.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, member.ID).Scan(&pending)
			return err == nil && pending == 0
		}, 15*time.Second, 25*time.Millisecond, "the capture took every Kratos change")
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT (payload->>'capture_position')::timestamptz FROM outbox
 WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1 AND payload->'authoring'='false'::jsonb
  AND payload->'actor_facts'='{}'::jsonb AND payload#>'{refs,actors}'=payload#>'{refs,subjects}'
  AND (payload#>>'{refs,actors,0}')::uuid=$1 ORDER BY id)`, f.member).Scan(&positions))
		return positions
	}
	require.Empty(t, notices())

	lifecycle := &app.ActorLifecycleConsumer{Hydra: hydraAdmin}
	f.services.SupportReset = &app.SecondFactorResetService{
		Repository: f.store, Provider: kratos.NewClient(provider.AdminURL, provider.PublicURL),
		RevokeProviderSessions: lifecycle.RevokeProviderSessions,
	}
	const query = `mutation($user: UUID!, $replace: Boolean!) {
  adminResetUserSecondFactor(resetData: {userID:$user, invalidatePassword:$replace}) {
    removedCredentialTypes passwordInvalidated sessionsRevoked
  }
}`
	var result struct{ AdminResetUserSecondFactor app.SecondFactorResetResult }
	args := map[string]any{"user": f.member, "replace": false}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, query, args, &result))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, query, map[string]any{"user": f.admin, "replace": false}, &result))
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, query, map[string]any{"user": f.outsider, "replace": false}, &result))
	for _, token := range sessions {
		do(http.MethodGet, provider.PublicURL+"/sessions/whoami", "", token, http.StatusOK, nil)
	}
	var effectCount int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND category='authentication'`, f.member).Scan(&effectCount))
	require.Zero(t, effectCount)
	require.Empty(t, f.call(t, f.admin, query, args, &result))
	login, err = hydraAdmin.LoginRequest(ctx, authorize())
	require.NoError(t, err)
	require.False(t, login.Skip)
	require.Equal(t, new(2), result.AdminResetUserSecondFactor.SessionsRevoked)
	require.Equal(t, []identity.SecondFactorCredential{identity.SecondFactorTOTP}, result.AdminResetUserSecondFactor.RemovedCredentialTypes)
	require.False(t, result.AdminResetUserSecondFactor.PasswordInvalidated)
	for _, token := range sessions {
		do(http.MethodGet, provider.PublicURL+"/sessions/whoami", "", token, http.StatusUnauthorized, nil)
	}

	rows, err := f.pool.Query(ctx, `SELECT action,outcome,correlation_id,initiator_id,payload->'removedCredentialTypes' FROM audit_entry
 WHERE subject_id=$1 AND category='authentication' AND action LIKE 'second_factor_reset%' ORDER BY created_at,id`, f.member)
	require.NoError(t, err)
	defer rows.Close()
	var actions, outcomes []string
	var correlations []uuid.UUID
	for rows.Next() {
		var action, outcome string
		var correlation, initiator uuid.UUID
		var removed []byte
		require.NoError(t, rows.Scan(&action, &outcome, &correlation, &initiator, &removed))
		require.Equal(t, f.admin, initiator)
		if outcome == "completed" {
			require.JSONEq(t, `["totp"]`, string(removed))
		}
		actions, outcomes, correlations = append(actions, action), append(outcomes, outcome), append(correlations, correlation)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"second_factor_reset_started", "second_factor_reset_completed"}, actions)
	require.Equal(t, []string{"requested", "completed"}, outcomes)
	require.Len(t, correlations, 2)
	require.Equal(t, correlations[0], correlations[1])

	var cutoff *time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT platform_sessions_not_before FROM identity_binding WHERE actor_id=$1`, f.member).Scan(&cutoff))
	require.NotNil(t, cutoff)
	told := notices()
	require.Len(t, told, 1, "one reset, one notice, as legacy sends")
	var observed []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT payload->>'method' FROM audit_entry WHERE subject_id=$1
 AND action='second_factor_changed' AND initiator_id=$2 AND initiator_role='system')`, f.member, core).Scan(&observed))
	require.Equal(t, []string{"totp"}, observed, "the capture audits the factor it saw go, as the system; the key-less identifier entry is none")
	assertSecondFactorNoticeSent(t, f.pool, f.store, f.member, told[0])

	// A later reset finds no second factor: the key-less WebAuthn identifier entry is none, so it stays and nobody is told.
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.outsider)
	require.NoError(t, err)
	args["replace"] = true
	require.Empty(t, f.call(t, f.outsider, query, args, &result))
	require.Empty(t, result.AdminResetUserSecondFactor.RemovedCredentialTypes)
	require.True(t, result.AdminResetUserSecondFactor.PasswordInvalidated)
	require.Equal(t, new(0), result.AdminResetUserSecondFactor.SessionsRevoked)
	var removed []byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->'removedCredentialTypes' FROM audit_entry
 WHERE subject_id=$1 AND category='authentication' AND outcome='completed' AND initiator_id=$2`, f.member, f.outsider).Scan(&removed))
	require.JSONEq(t, `[]`, string(removed))
	require.Len(t, notices(), 1, "a reset that removes no second factor tells nobody")
	var flow struct{ ID uuid.UUID }
	do(http.MethodGet, provider.PublicURL+"/self-service/login/api", "", "", http.StatusOK, &flow)
	do(http.MethodPost, provider.PublicURL+"/self-service/login?flow="+flow.ID.String(),
		fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, password), "", http.StatusBadRequest, nil)
}
