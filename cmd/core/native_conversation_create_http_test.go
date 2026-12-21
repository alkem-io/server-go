package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeConversationCreateThroughPlatformSession(t *testing.T) {
	// Serial: it asserts that no sync re-read arrives within 100 ms, which load from other tests would hide.
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	alice, aliceSubject := convOtherActor(t, pool, "creator", "Room creator")
	bob, bobSubject := convOtherActor(t, pool, "recipient", "Room recipient")
	declining, _ := convOtherActor(t, pool, "declining", "Declining recipient")
	org := createRoomOrganization(t, pool, alice)
	setCreateRoomContact(t, pool, alice, "any_registered")
	setCreateRoomContact(t, pool, bob, "any_registered")
	setCreateRoomContact(t, pool, declining, "nobody")
	setCreateRoomContact(t, pool, org, "nobody")

	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	require.NoError(t, redis.Ping(ctx).Err())
	sessions := redisadapter.NewStore(redis, time.Hour, time.Hour)
	cookies := &middleware.SessionConfig{Store: sessions, CookieName: "alkemio-create-room",
		Key: []byte(strings.Repeat("s", 32)), IdleTTL: time.Hour}
	core, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	resolver := &app.ActorResolver{Actors: store}
	logger := zap.NewNop()
	admission := &matrixclient.SessionAuth{
		Resolver: middleware.NewSessionResolver(middleware.AuthConfig{Session: cookies, Resolve: resolver.Resolve}),
		Devices:  &app.MatrixSessionDeviceService{},
		Logger:   logger,
	}
	matrixConfig := config.Matrix{ServerName: "platform.test", PublicHomeserverURL: "https://platform.test", MaxRequestBytes: 64 << 10}
	envelopes, err := matrixclient.NewEnvelopes(matrixConfig, core)
	require.NoError(t, err)
	ids := envelopes.IDs
	tokens, err := matrixclient.NewSyncTokens([]byte(strings.Repeat("t", 32)))
	require.NoError(t, err)
	sync := &matrixclient.SyncRoutes{Envelopes: envelopes, Tokens: tokens, Logger: logger,
		MaxTimeout: 30 * time.Second, MaxRequestBytes: matrixConfig.MaxRequestBytes, Deliveries: store}
	wakes := postgres.NewNativeStreamWakes(source, logger)
	connected, _, unsubscribe := wakes.SubscribeActor(uuid.Nil)
	go wakes.Run(ctx)
	defer unsubscribe()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("Matrix wake listener did not connect")
	}
	reads := make(chan int, 1)
	reader := observedConversationReader{ConversationReader: store, reads: reads}
	formation := &app.ConversationService{Rooms: store}
	create := &matrixclient.CreateRoomHandler{Conversations: formation, IDs: ids,
		Logger: logger, MaxRequestBytes: matrixConfig.MaxRequestBytes}
	leave := &matrixclient.LeaveRoomHandler{Conversations: &app.NativeConversationLeaveService{Repository: store},
		IDs: ids, Logger: logger, MaxRequestBytes: matrixConfig.MaxRequestBytes}
	router := chi.NewRouter()
	gateway, err := matrixclient.NewGateway(admission, nil, "https://platform.test")
	require.NoError(t, err)
	router.Group(func(r chi.Router) {
		r.Use(gateway.Boundary)
		matrixclient.Mount(r, matrixclient.RouteGroup{
			Authenticate: func(next http.Handler) http.Handler {
				return gateway.Admit(next, false)
			},
			Routes: func(r chi.Router) {
				sync.ConversationStrictRoutes(reader, wakes)(r)
				sync.ConversationPeekRoutes(reader)(r)
				create.Routes(r)
				leave.Routes(r)
			},
		})
	})

	aliceCookie := createRoomSessionCookie(t, cookies, alice, aliceSubject)
	bobCookie := createRoomSessionCookie(t, cookies, bob, bobSubject)
	aliceTab, bobTab := uuid.NewString(), uuid.NewString()
	direct := func(peer uuid.UUID) string {
		return fmt.Sprintf(`{"is_direct":true,"preset":"trusted_private_chat","invite":[%q],"power_level_content_override":{"invite":0,"events":{"m.call.member":0}}}`, ids.User(peer))
	}
	newRequest := func(ctx context.Context, method, path, body, tab string, cookie *http.Cookie) *http.Request {
		r := httptest.NewRequestWithContext(ctx, method, "/_matrix/client"+path, strings.NewReader(body))
		r.Header.Set("X-Alkemio-Client", "web")
		r.Header.Set("X-Alkemio-Client-Instance", tab)
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		return r
	}
	request := func(method, path, body, tab string, cookie *http.Cookie, status int) map[string]json.RawMessage {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, newRequest(ctx, method, path, body, tab, cookie))
		require.Equal(t, status, w.Code, "%s", w.Body)
		var response map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
	createRoom := func(body, tab string, cookie *http.Cookie, status int) map[string]json.RawMessage {
		return request(http.MethodPost, "/v3/createRoom", body, tab, cookie, status)
	}
	before := request(http.MethodGet, "/v3/sync", "", aliceTab, aliceCookie, http.StatusOK)
	require.NotContains(t, createRoom(direct(bob), aliceTab, nil, http.StatusUnauthorized), "room_id")
	denied := createRoom(direct(declining), aliceTab, aliceCookie, http.StatusForbidden)
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, denied["errcode"]))
	require.NotContains(t, denied, "room_id")
	pollCtx, cancelPoll := context.WithTimeout(ctx, 5*time.Second)
	defer cancelPoll()
	poll := newRequest(pollCtx, http.MethodGet,
		"/v3/sync?timeout=30000&since="+url.QueryEscape(convJSONString(t, before["next_batch"])), "", aliceTab, aliceCookie)
	waiting := httptest.NewRecorder()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		router.ServeHTTP(waiting, poll)
	}()
	awaitEmptyPoll := func() {
		select {
		case count := <-reads:
			require.Zero(t, count, "the armed sync starts before the room exists")
		case <-pollDone:
			t.Fatal("sync finished before the room was created")
		case <-pollCtx.Done():
			t.Fatal("sync did not read its snapshot")
		}
	}
	awaitEmptyPoll()
	_, err = pool.Exec(ctx, `SELECT pg_notify($1,$2)`, pgscope.NativeStreamChannel, uuid.NewString())
	require.NoError(t, err)
	select {
	case <-reads:
		t.Fatal("an unrelated room hint must not re-read sync")
	case <-time.After(100 * time.Millisecond):
	}
	created := createRoom(direct(bob), aliceTab, aliceCookie, http.StatusOK)
	directID := convJSONString(t, created["room_id"])
	select {
	case <-pollDone:
		require.Equal(t, http.StatusOK, waiting.Code)
		var page struct {
			Rooms struct{ Join map[string]json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(waiting.Body.Bytes(), &page))
		require.Contains(t, page.Rooms.Join, directID, "the creation commit releases sync with the empty joined room")
	case <-pollCtx.Done():
		t.Fatal("creating a room with no messages did not release sync")
	}
	duplicate := createRoom(direct(alice), bobTab, bobCookie, http.StatusForbidden)
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, duplicate["errcode"]))
	require.NotContains(t, duplicate, "room_id")

	group := createRoom(fmt.Sprintf(`{"preset":"private_chat","invite":[%q,%q],"invite_3pid":[],"name":"Launch room","topic":"Launch decisions"}`,
		ids.User(declining), ids.User(bob)),
		aliceTab, aliceCookie, http.StatusOK)
	groupID := convJSONString(t, group["room_id"])
	groupRoom, err := ids.ParseRoom(groupID)
	require.NoError(t, err)
	var invited bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM credential WHERE resource_id=$1 AND actor_id=$2)`,
		groupRoom, declining).Scan(&invited))
	require.False(t, invited, "a denied invitee never becomes a group member")
	for _, viewer := range []struct {
		peer      uuid.UUID
		path, tab string
		cookie    *http.Cookie
	}{
		{bob, "/v3/sync?since=" + url.QueryEscape(convJSONString(t, before["next_batch"])), aliceTab, aliceCookie},
		{alice, "/v3/sync", bobTab, bobCookie},
	} {
		page := request(http.MethodGet, viewer.path, "", viewer.tab, viewer.cookie, http.StatusOK)
		var rooms struct {
			Join map[string]json.RawMessage `json:"join"`
		}
		require.NoError(t, json.Unmarshal(page["rooms"], &rooms))
		require.Contains(t, rooms.Join, directID)
		require.Contains(t, string(rooms.Join[groupID]), `"name":"Launch room"`)
		require.JSONEq(t, fmt.Sprintf(`{"events":[{"type":"m.direct","content":{%q:[%q]}}]}`, ids.User(viewer.peer), directID),
			string(page["account_data"]))
	}
	request(http.MethodPost, "/v3/rooms/"+url.PathEscape(directID)+"/leave", "{}", aliceTab, aliceCookie, http.StatusOK)
	request(http.MethodPost, "/v3/rooms/"+url.PathEscape(directID)+"/leave", "{}", bobTab, bobCookie, http.StatusOK)
	left := request(http.MethodGet, "/v3/sync", "", aliceTab, aliceCookie, http.StatusOK)
	require.NotContains(t, string(left["account_data"]), directID)
	setCreateRoomContact(t, pool, bob, "nobody")
	require.NotContains(t, createRoom(direct(bob), aliceTab, aliceCookie, http.StatusForbidden), "room_id")
	setCreateRoomContact(t, pool, bob, "any_registered")
	rejoined := createRoom(direct(bob), aliceTab, aliceCookie, http.StatusOK)
	require.Equal(t, directID, convJSONString(t, rejoined["room_id"]))
	afterRejoin := request(http.MethodGet, "/v3/sync", "", aliceTab, aliceCookie, http.StatusOK)
	require.Contains(t, string(afterRejoin["account_data"]), directID)
	peerStillLeft := request(http.MethodGet, "/v3/sync", "", bobTab, bobCookie, http.StatusOK)
	require.NotContains(t, string(peerStillLeft["account_data"]), directID)
	require.NotContains(t, createRoom(direct(bob), aliceTab, aliceCookie, http.StatusForbidden), "room_id")
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM room WHERE kind IN ('direct', 'group')`).Scan(&count))
	require.Equal(t, 2, count, "neither refused request leaves a room")

	require.NotContains(t, createRoom(direct(org), aliceTab, nil, http.StatusUnauthorized), "room_id")
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, createRoom(direct(org), aliceTab, aliceCookie, http.StatusForbidden)["errcode"]))
	setCreateRoomContact(t, pool, org, "any_registered")
	organizationRoom := createRoom(direct(org), aliceTab, aliceCookie, http.StatusOK)
	organizationRoomID, err := ids.ParseRoom(convJSONString(t, organizationRoom["room_id"]))
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE resource_id=$1 AND role::text='admin' AND actor_id IN ($2,$3)`,
		organizationRoomID, alice, org).Scan(&count))
	require.Equal(t, 2, count)

	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$3,'admin'),($2,$3,'associate') ON CONFLICT DO NOTHING`, alice, bob, org)
	require.NoError(t, err)
	asOrg := func(peer uuid.UUID) string {
		return fmt.Sprintf(`{"onBehalfOf":%q,"is_direct":true,"invite":[%q]}`, org, ids.User(peer))
	}
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, createRoom(asOrg(alice), bobTab, bobCookie, http.StatusForbidden)["errcode"]))
	unknown := fmt.Sprintf(`{"onBehalfOf":%q,"invite":[%q]}`, uuid.New(), ids.User(bob))
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, createRoom(unknown, aliceTab, aliceCookie, http.StatusForbidden)["errcode"]))
	require.Equal(t, "M_INVALID_PARAM", convJSONString(t, createRoom(asOrg(org), aliceTab, aliceCookie, http.StatusBadRequest)["errcode"]))
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, createRoom(asOrg(declining), aliceTab, aliceCookie, http.StatusForbidden)["errcode"]))
	// This is the same direct pair as Alice's earlier request in the opposite direction.
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, createRoom(asOrg(alice), aliceTab, aliceCookie, http.StatusForbidden)["errcode"]))

	actingCreated := createRoom(asOrg(bob), aliceTab, aliceCookie, http.StatusOK)
	roomID, err := ids.ParseRoom(convJSONString(t, actingCreated["room_id"]))
	require.NoError(t, err)
	var creator uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT created_by FROM entity WHERE id=$1`, roomID).Scan(&creator))
	require.Equal(t, org, creator)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE resource_id=$1 AND role::text='admin' AND actor_id IN ($2,$3) AND issued_by=$2`,
		roomID, org, bob).Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE resource_id=$1 AND actor_id=$2`, roomID, alice).Scan(&count))
	require.Zero(t, count)

	self := createRoom(fmt.Sprintf(`{"invite":[%q]}`, ids.User(bob)), aliceTab, aliceCookie, http.StatusOK)
	selfRoomID, err := ids.ParseRoom(convJSONString(t, self["room_id"]))
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT created_by FROM entity WHERE id=$1`, selfRoomID).Scan(&creator))
	require.Equal(t, alice, creator)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM room WHERE kind IN ('direct', 'group')`).Scan(&count))
	require.Equal(t, 5, count, "refused act-as requests leave no room")

	_, err = formation.CreateConversation(ctx, app.CreateConversationInput{Invitees: []uuid.UUID{bob}})
	require.ErrorIs(t, err, domain.ErrForbidden)
	requestCtx := app.WithActor(ctx, app.ActorContext{Requester: alice, Effective: alice})
	for _, subject := range []uuid.UUID{org, alice} {
		room, err := formation.CreateConversation(requestCtx, app.CreateConversationInput{Invitees: []uuid.UUID{bob}, OnBehalfOf: &subject})
		require.NoError(t, err)
		require.NoError(t, pool.QueryRow(ctx, `SELECT created_by FROM entity WHERE id=$1`, room).Scan(&creator))
		require.Equal(t, subject, creator)
	}
	require.Equal(t, alice, app.ActorFrom(requestCtx).Effective, "separate intents do not overwrite their request's actor")
}

type observedConversationReader struct {
	matrixclient.ConversationReader
	reads chan<- int
}

func (r observedConversationReader) ReadConversationSync(ctx context.Context, req app.ConversationSyncRead) (app.ConversationSyncPage, error) {
	page, err := r.ConversationReader.ReadConversationSync(ctx, req)
	if req.Since != nil && err == nil {
		count := 0
		for _, room := range page.Rooms {
			if room.IsConversation {
				count++
			}
		}
		select {
		case r.reads <- count:
		default:
		}
	}
	return page, err
}

func setCreateRoomContact(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, contact string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,entity_type,'contact',ROW('string',NULL,NULL,$2)::authz_scalar FROM entity WHERE id=$1
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, actor, contact)
		return err
	}))
}

func createRoomOrganization(t *testing.T, pool *pgxpool.Pool, creator uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var organization uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (create_organization(NULL,'Conversation organization',p_created_by=>$1)->>'organization_id')::uuid`,
			creator).Scan(&organization)
	}))
	return organization
}

func createRoomSessionCookie(t *testing.T, cookies *middleware.SessionConfig, actor, subject uuid.UUID) *http.Cookie {
	t.Helper()
	now := time.Now()
	sid, err := cookies.Store.Create(t.Context(), &session.Session{
		ActorID: actor, Sub: subject, ClientID: "alkemio-web-go",
		CreatedAt: now.Unix(), AbsoluteExpiresAt: now.Add(time.Hour).Unix(),
		ExpiresAt: now.Add(time.Hour).Unix(), AccessToken: uuid.NewString(), IDToken: uuid.NewString(),
	})
	require.NoError(t, err)
	return cookies.SessionCookie(middleware.SignSession(sid, cookies.Key), 3600)
}
