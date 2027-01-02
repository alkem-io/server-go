package postgres

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type typingSessionAbsent struct{}

func (typingSessionAbsent) Resolve(context.Context, *http.Request) app.SessionResolution {
	return app.SessionResolution{State: app.SessionAbsent}
}

func (typingSessionAbsent) ApplyRenewal(http.ResponseWriter, app.SessionRenewal) {}

func (typingSessionAbsent) Recheck(context.Context, string) app.SessionResolution {
	return app.SessionResolution{State: app.SessionAbsent}
}

func TestMatrixTypingUsesCurrentSendAuthorityAndSharedExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, recipient, outsider := creationTestActors(t, pool)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(conversationCreateActor(ctx, author),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{recipient}})
	require.NoError(t, err)

	redisAddr := config.IntegrationRedisAddr()
	require.NotEmpty(t, redisAddr, "REDIS_ADDR required")
	writerRedis := goredis.NewClient(&goredis.Options{Addr: redisAddr})
	readerRedis := goredis.NewClient(&goredis.Options{Addr: redisAddr})
	t.Cleanup(func() { _ = writerRedis.Close(); _ = readerRedis.Close() })
	writer := redisadapter.NewTyping(writerRedis, time.Minute)
	reader := redisadapter.NewTyping(readerRedis, time.Minute)

	provider := make(matrixTypingProvider)
	for _, actor := range []uuid.UUID{author, recipient, outsider} {
		fixture := (nativeIdentityFixture{pool: pool}).withBearer(t, actor)
		grant, err := store.DeviceGrants().DeviceGrant(fixture.context(ctx), actor, "native-writer-device")
		require.NoError(t, err)
		provider[actor.String()] = app.MatrixPrincipal{
			RequesterID: actor, EffectiveID: actor, DeviceID: grant.DeviceID, ClientID: grant.ClientID,
			Subject: grant.Subject, ConsentRequestID: grant.ConsentRequestID,
		}
	}
	auth := &matrixclient.Auth{Provider: provider, Grants: store.DeviceGrants(), Logger: zap.NewNop(),
		Resolve: func(ctx context.Context, actor, subject uuid.UUID) (app.ActorContext, error) {
			_, err := store.AdmitActor(ctx, actor, nil, false)
			return app.ActorContext{Requester: actor, Effective: actor, KratosID: subject}, err
		}}
	ids := matrixclient.MatrixIDs{Server: "typing.test"}
	state := &matrixclient.StateHandler{Typing: &app.NativeTypingService{Repository: store, Store: writer},
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 1024}
	router := chi.NewRouter()
	gateway, err := matrixclient.NewGateway(&matrixclient.SessionAuth{Resolver: typingSessionAbsent{}}, auth, "https://typing.test",
		&app.BootService{Reader: &app.SubtreeService{Repository: store}})
	require.NoError(t, err)
	matrixclient.Mount(router, matrixclient.RouteGroup{Authenticate: func(next http.Handler) http.Handler {
		return gateway.Admit(next, false)
	}, Routes: state.TypingRoutes})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	first, second := &http.Client{Timeout: 5 * time.Second}, &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(first.CloseIdleConnections)
	t.Cleanup(second.CloseIdleConnections)
	put := func(client *http.Client, actor, pathActor uuid.UUID, body string, status int) {
		t.Helper()
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(ids.Room(room)) + "/typing/" + url.PathEscape(ids.User(pathActor))
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+actor.String())
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		payload, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, status, resp.StatusCode, string(payload))
	}
	expectTypists := func(at time.Time, expected ...uuid.UUID) {
		t.Helper()
		typing, _, err := reader.Typists(ctx, []uuid.UUID{room}, at)
		require.NoError(t, err)
		require.ElementsMatch(t, expected, typing[room])
	}

	put(second, outsider, outsider, `{"typing":true}`, http.StatusForbidden)
	put(second, recipient, author, `{"typing":true}`, http.StatusForbidden)
	expectTypists(time.Now())
	for _, tc := range []struct {
		body string
		ttl  time.Duration
	}{
		{`{"typing":true}`, 30 * time.Second},
		{`{"typing":true,"timeout":60000}`, time.Minute},
		{`{"typing":true,"timeout":300000}`, 2 * time.Minute},
	} {
		before := time.Now()
		put(first, author, author, tc.body, http.StatusOK)
		expectTypists(before.Add(tc.ttl-time.Millisecond), author)
		expectTypists(time.Now().Add(tc.ttl + time.Millisecond))
	}
	put(second, recipient, recipient, `{"typing":true}`, http.StatusOK)
	expectTypists(time.Now(), author, recipient)
	put(first, author, author, `{"typing":false}`, http.StatusOK)
	expectTypists(time.Now(), recipient)
	put(second, recipient, recipient, `{"typing":false}`, http.StatusOK)
	expectTypists(time.Now())

	_, err = pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
VALUES ($1,'user','contact',ROW('string',NULL,NULL,'nobody')::authz_scalar)
ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, recipient)
	require.NoError(t, err)
	var readable bool
	require.NoError(t, store.WithReadTransaction(conversationCreateActor(ctx, author), func(ctx context.Context, bound *BoundStore) error {
		return bound.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM authz_evaluate(ARRAY[ROW($1::uuid,'READ')::authz_demand],false) v
WHERE v.allowed)`, room).Scan(&readable)
	}))
	require.True(t, readable, "the contact change preserves room READ")
	put(first, author, author, `{"typing":true}`, http.StatusForbidden)
	expectTypists(time.Now())

	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1`, room).Scan(&count))
	require.Zero(t, count, "typing creates no durable message")
}

func TestMatrixTypingUsesConfiguredMaximum(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	author, recipient, _ := creationTestActors(t, pool)
	ctx := conversationCreateActor(t.Context(), author)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(ctx,
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{recipient}})
	require.NoError(t, err)
	policy, err := store.TypingPolicy(ctx, room)
	require.NoError(t, err)
	require.Equal(t, app.NativeTypingPolicy{Allowed: true, TimeoutDefault: 30 * time.Second, TimeoutMax: 120 * time.Second}, policy)
	deployment := config.DefaultCorePolicy()
	deployment.Matrix.TypingTimeoutMax = 15 * time.Second
	store = NewStore(pgscope.New(pool), deployment)
	policy, err = store.TypingPolicy(ctx, room)
	require.NoError(t, err)
	require.Equal(t, app.NativeTypingPolicy{Allowed: true, TimeoutDefault: 15 * time.Second, TimeoutMax: 15 * time.Second}, policy)
}

type matrixTypingProvider map[string]app.MatrixPrincipal

func (p matrixTypingProvider) Authenticate(_ context.Context, token string) (*app.MatrixPrincipal, error) {
	verified, ok := p[token]
	if !ok {
		return nil, app.ErrUnauthenticated
	}
	return &verified, nil
}
