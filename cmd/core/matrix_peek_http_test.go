package main

import (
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
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixPeekHTTP(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	member, _ := convOtherActor(t, pool, "peek-member", "Peek member")
	peer, _ := convOtherActor(t, pool, "peek-peer", "Peek peer")
	public := peekForumRoom(t, pool, member)
	private := convRoom(t, pool, member, peer, false)
	publicEvent := convImportedText(t, pool, public, member, 1000, "public peek fixture")
	privateEvent := convImportedText(t, pool, private, member, 1000, "private peek fixture")
	var guest uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT create_guest_graph('Peek guest',$1,now()+interval '1 day')`, uuid.NewString()).Scan(&guest)
	}))

	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	require.NoError(t, redis.Ping(ctx).Err())
	cookies := &middleware.SessionConfig{Store: redisadapter.NewStore(redis, time.Hour, time.Hour),
		CookieName: "alkemio-peek", Key: []byte(strings.Repeat("s", 32)), IdleTTL: time.Hour}
	cfg := &config.Config{Identity: config.Identity{PublicBaseURL: "https://platform.test"},
		Matrix: config.Matrix{ServerName: "platform.test", PublicHomeserverURL: "https://platform.test", MaxRequestBytes: 1 << 20,
			Sync: config.MatrixSync{TokenKey: strings.Repeat("ef", 32), MaxWait: time.Second}}}
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	core, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	auth := buildAuthConfig(ctx, cfg, store, cookies)
	routes, err := conversationMatrixRoutes(ctx, cfg, auth, store, source, redis, core, convHostedBearer{}, nil, zap.NewNop())
	require.NoError(t, err)
	router := chi.NewRouter()
	routes.mount(router, zap.NewNop())
	entry := forwardMatrixTestRequests(router, router, false)
	ids := matrixclient.MatrixIDs{Server: "platform.test"}
	tab := uuid.NewString()
	request := func(method, path string, cookie *http.Cookie, instance string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, "/_matrix/client"+path, strings.NewReader(`{}`))
		r.Header.Set("X-Alkemio-Client", "web")
		if instance != "" {
			r.Header.Set("X-Alkemio-Client-Instance", instance)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		entry.ServeHTTP(res, r)
		return res
	}
	roomPath := func(version string, room uuid.UUID) string {
		return "/" + version + "/rooms/" + url.PathEscape(ids.Room(room))
	}
	publicPath, privatePath := roomPath("v3", public), roomPath("v3", private)
	publicEventID, privateEventID := url.PathEscape(matrixclient.Event(publicEvent)), url.PathEscape(matrixclient.Event(privateEvent))
	for _, read := range []struct{ public, private, contains string }{
		{publicPath + "/messages?dir=b", privatePath + "/messages?dir=b", "public peek fixture"},
		{publicPath + "/event/" + publicEventID, privatePath + "/event/" + privateEventID, "public peek fixture"},
		{publicPath + "/context/" + publicEventID, privatePath + "/context/" + privateEventID, "public peek fixture"},
		{roomPath("v1", public) + "/relations/" + publicEventID, roomPath("v1", private) + "/relations/" + privateEventID, `"chunk"`},
		{roomPath("v1", public) + "/threads", roomPath("v1", private) + "/threads", `"chunk"`},
		{publicPath + "/state", privatePath + "/state", `"world_readable"`},
		{publicPath + "/state/m.room.history_visibility", privatePath + "/state/m.room.history_visibility", `"world_readable"`},
	} {
		res := request(http.MethodGet, read.public, nil, tab)
		require.Equal(t, http.StatusOK, res.Code, "%s: %s", read.public, res.Body)
		require.Contains(t, res.Body.String(), read.contains)
		res = request(http.MethodGet, read.private, nil, tab)
		require.Equal(t, http.StatusNotFound, res.Code, "%s: %s", read.private, res.Body)
		require.Contains(t, res.Body.String(), `"M_NOT_FOUND"`)
		require.NotContains(t, res.Body.String(), "private peek fixture")
	}
	for _, read := range []string{"/event/", "/context/"} {
		res := request(http.MethodGet, publicPath+read+privateEventID, nil, tab)
		require.Equal(t, http.StatusNotFound, res.Code, res.Body.String())
		require.Contains(t, res.Body.String(), `"M_NOT_FOUND"`)
		require.NotContains(t, res.Body.String(), "private peek fixture")
	}

	for _, strict := range []struct{ method, path string }{
		{http.MethodGet, "/v3/sync"}, {http.MethodGet, publicPath + "/members"},
		{http.MethodGet, publicPath + "/joined_members"},
		{http.MethodGet, "/v3/user/" + url.PathEscape(ids.User(member)) + "/rooms/" + url.PathEscape(ids.Room(public)) + "/tags"},
		{http.MethodGet, "/v3/user/" + url.PathEscape(ids.User(member)) + "/account_data/m.direct"},
		{http.MethodPut, publicPath + "/send/m.room.message/peek"},
	} {
		res := request(strict.method, strict.path, nil, tab)
		require.Equal(t, http.StatusUnauthorized, res.Code, "%s: %s", strict.path, res.Body)
	}
	// The instance header is not read: an anonymous web peek without one reads the public room as any peek does.
	res := request(http.MethodGet, publicPath+"/messages?dir=b", nil, "")
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	for _, value := range []string{"invalid", middleware.SignSession(uuid.NewString(), cookies.Key)} {
		res = request(http.MethodGet, publicPath+"/messages?dir=b", cookies.SessionCookie(value, 3600), tab)
		require.Equal(t, http.StatusUnauthorized, res.Code, res.Body.String())
		require.Contains(t, res.Body.String(), `"M_UNKNOWN_TOKEN"`)
	}
	withAuthorization := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client"+publicPath+"/messages?dir=b", nil)
	withAuthorization.Header.Set("X-Alkemio-Client", "web")
	withAuthorization.Header.Set("X-Alkemio-Client-Instance", tab)
	withAuthorization.Header.Set("Authorization", "invalid")
	res = httptest.NewRecorder()
	entry.ServeHTTP(res, withAuthorization)
	require.Equal(t, http.StatusUnauthorized, res.Code, res.Body.String())

	now := time.Now()
	sid, err := cookies.Store.Create(ctx, &session.Session{ActorID: guest, AMR: []string{"share-link"}, CreatedAt: now.Unix(),
		AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ExpiresAt: now.Add(time.Hour).Unix()})
	require.NoError(t, err)
	cookie := cookies.SessionCookie(middleware.SignSession(sid, cookies.Key), 3600)
	res = request(http.MethodGet, "/v3/account/whoami", cookie, tab)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Contains(t, res.Body.String(), ids.User(guest))
	res = request(http.MethodGet, publicPath+"/messages?dir=b", cookie, tab)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Contains(t, res.Body.String(), "public peek fixture")
	res = request(http.MethodGet, privatePath+"/messages?dir=b", cookie, tab)
	require.Equal(t, http.StatusForbidden, res.Code, res.Body.String())
	res = request(http.MethodGet, privatePath+"/event/"+privateEventID, cookie, tab)
	require.Equal(t, http.StatusNotFound, res.Code, res.Body.String())
}

func peekForumRoom(t *testing.T, pool *pgxpool.Pool, author uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var post, room uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',id,NULL,'Peek fixture',p_created_by=>$1),'text'
 FROM entity WHERE entity_type='forum_category' ORDER BY id LIMIT 1 RETURNING id`, author).Scan(&post); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','discussion_privacy',ROW('string',NULL,NULL,'public')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Peek fixture',p_created_by=>$2),'comments') RETURNING id`, post, author).Scan(&room)
	}))
	return room
}
