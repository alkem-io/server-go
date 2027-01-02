package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	gqladapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestConversationMatrixHTTP(t *testing.T) {
	// Serial: writes to the shard's Elasticsearch.
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	space, member, memberSub := runtimeStartupSpace(t, pool)
	outsider, outsiderSub := convOtherActor(t, pool, "other", "Other user")
	peer, peerSub := convOtherActor(t, pool, "peer", "Direct peer")
	room := convRoom(t, pool, member, peer, false)
	directRoom := convRoom(t, pool, member, peer, true)
	first := convImportedText(t, pool, room, member, 1000, "older")
	second := convImportedText(t, pool, room, member, 1001, "latest")
	convImportedEvent(t, pool, directRoom, member, 1001, "media", nil)

	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	require.NoError(t, redis.Ping(ctx).Err())
	sc := &middleware.SessionConfig{
		Store: redisadapter.NewStore(redis, time.Hour, time.Hour), CookieName: "alkemio-test",
		Key: []byte(strings.Repeat("s", 32)), IdleTTL: time.Hour,
	}
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		meta := map[string]string{"issuer": origin, "authorization_endpoint": origin + "/auth",
			"token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks",
			"end_session_endpoint": origin + "/logout", "revocation_endpoint": origin + "/revoke"}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(meta)
	}))
	t.Cleanup(issuer.Close)
	cfg := &config.Config{
		Public: config.Public{KratosPublicBaseURL: "https://platform.test/api/kratos", Boot: config.PublicBoot{AuthProviders: []string{}, Links: []byte(
			`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)}},
		Identity: config.Identity{PublicBaseURL: "https://platform.test", OIDC: config.OIDC{
			IssuerURL: issuer.URL, ClientID: "alkemio-web-go", RedirectURI: "https://platform.test/api/auth/oidc/callback", HTTPTimeout: time.Second,
		}},
		Matrix: config.Matrix{ServerName: "platform.test", PublicHomeserverURL: "https://platform.test",
			MaxRequestBytes: 1 << 20, Sync: config.MatrixSync{TokenKey: strings.Repeat("ab", 32), MaxWait: time.Second, DBSlots: 8}},
	}
	faults := &convStorageFaults{}
	requestConfig := pool.Config()
	requestConfig.ConnConfig.Tracer = faults
	requestPool, err := pgxpool.NewWithConfig(ctx, requestConfig)
	require.NoError(t, err)
	t.Cleanup(requestPool.Close)
	source := pgscope.New(requestPool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	_, err = store.ReadConversationSync(ctx, app.ConversationSyncRead{Limit: -1})
	require.ErrorIs(t, err, domain.ErrInvalid)
	logger := zap.NewNop()
	configureCoreNotificationFixture(t, cfg, "")
	services, err := buildSpacesServices(ctx, requestPool, store, cfg, logger)
	require.NoError(t, err)
	require.NoError(t, services.loadPublicConfig(ctx, store, cfg))
	core := services.CoreServiceActor
	auth := buildAuthConfig(ctx, cfg, store, sc)
	bearer := convHostedBearer{principal: app.MatrixPrincipal{
		Subject: memberSub, RequesterID: member, EffectiveID: member,
		ClientID: "element-web", DeviceID: "hosted-element-device", ConsentRequestID: uuid.New(),
	}, outsider: app.MatrixPrincipal{
		Subject: outsiderSub, RequesterID: outsider, EffectiveID: outsider,
		ClientID: "element-web", DeviceID: "outsider-element-device", ConsentRequestID: uuid.New(),
	}}
	t.Run("startup requires session authority and signing configuration", func(t *testing.T) {
		unbound := auth
		unbound.Session = &middleware.SessionConfig{}
		routes, err := conversationMatrixRoutes(ctx, cfg, unbound, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.ErrorContains(t, err, "matrix platform session store is required")
		require.Nil(t, routes)

		badOrigin := *cfg
		badOrigin.Identity.PublicBaseURL += "/wrong"
		routes, err = conversationMatrixRoutes(ctx, &badOrigin, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.ErrorContains(t, err, "invalid Matrix session platform origin")
		require.Nil(t, routes)

		routes, err = conversationMatrixRoutes(ctx, cfg, auth, store, source, redis, uuid.Nil, bearer, nil, noHubOrigins{}, logger)
		require.ErrorContains(t, err, "core service actor unresolved")
		require.Nil(t, routes)

		badKey := *cfg
		badKey.Matrix.Sync.TokenKey = "short"
		routes, err = conversationMatrixRoutes(ctx, &badKey, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.ErrorContains(t, err, "sync token key must be at least 32 bytes")
		require.Nil(t, routes)

		routes, err = conversationMatrixRoutes(ctx, cfg, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.NoError(t, err)
		require.NotNil(t, routes)

		disabled := *cfg
		disabled.Matrix.ServerName = ""
		routes, err = conversationMatrixRoutes(ctx, &disabled, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.NoError(t, err, "Matrix-disabled startup builds no routes")
		require.Nil(t, routes)

		markersQuery := "MatrixReadMarkerKinds"
		faults.query.Store(&markersQuery)
		defer faults.query.Store(nil)
		routes, err = conversationMatrixRoutes(ctx, cfg, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.ErrorContains(t, err, "bind Matrix read markers")
		require.Nil(t, routes)
	})
	t.Run("startup requires the declared sync kinds", func(t *testing.T) {
		for _, kindName := range []string{"room_tags", "sync_delivery"} {
			t.Run(kindName, func(t *testing.T) {
				const rename = `UPDATE attribute_type SET name=$2 WHERE namespace='native' AND kind='actor_state' AND name=$1`
				hidden := kindName + "_unavailable"
				changed, err := pool.Exec(ctx, rename, kindName, hidden)
				require.NoError(t, err)
				require.EqualValues(t, 1, changed.RowsAffected())
				t.Cleanup(func() {
					_, err := pool.Exec(context.WithoutCancel(ctx), rename, hidden, kindName)
					require.NoError(t, err)
				})
				routes, err := conversationMatrixRoutes(ctx, cfg, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
				require.ErrorIs(t, err, domain.ErrKindUnbound)
				require.ErrorContains(t, err, "load Matrix sync policy")
				require.Nil(t, routes)
			})
		}
	})
	executable := generated.NewExecutableSchema(generated.Config{
		Directives: resolver.Directives(), Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: cfg},
	})
	private := middleware.Auth(auth, logger, gqladapter.NewServer(executable, false, false))
	matrix, err := conversationMatrixRoutes(ctx, cfg, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
	require.NoError(t, err)
	router, err := buildRouter(ctx, routerDeps{cfg: cfg, pool: pool, rdb: redis,
		sessionCfg: sc, private: private, logger: logger, identity: &identityRuntime{actor: app.ActorResolver{Actors: store}}, matrix: matrix.mountPublic})
	require.NoError(t, err)
	privateMatrix := chi.NewRouter()
	matrix.mount(privateMatrix, logger)
	invalidGateway := httptest.NewRecorder()
	privateMatrix.ServeHTTP(invalidGateway, httptest.NewRequestWithContext(ctx, http.MethodGet, matrixForwardAuthPath, nil))
	require.Equal(t, http.StatusBadRequest, invalidGateway.Code)
	require.Contains(t, invalidGateway.Body.String(), "invalid forwarded Matrix URI")
	router.Handle("/_matrix/client/*", forwardMatrixTestRequests(privateMatrix, privateMatrix, false))
	testMatrixHostedBearer(t, pool, router, bearer, room)
	testMatrixSearch(t, pool, store, matrix, router, core, member, peer, outsider)

	cookie := func(actor, sub uuid.UUID) *http.Cookie {
		now := time.Now()
		sid, err := sc.Store.Create(ctx, &session.Session{
			ActorID: actor, Sub: sub, ClientID: cfg.Identity.OIDC.ClientID,
			CreatedAt: now.Unix(), AbsoluteExpiresAt: now.Add(time.Hour).Unix(),
			ExpiresAt: now.Add(time.Hour).Unix(), AccessToken: uuid.NewString(), IDToken: uuid.NewString(),
		})
		require.NoError(t, err)
		return sc.SessionCookie(middleware.SignSession(sid, sc.Key), 3600)
	}
	tab := uuid.NewString()
	t.Run("storage only accepts admitted Matrix commands", func(t *testing.T) {
		writer := store.NativeMessageWriter(nil)
		actor := app.WithActor(ctx, app.ActorContext{Requester: member, Effective: member})
		admitted := app.WithMessageIdentity(actor, app.MessageIdentity{
			Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession, DeviceID: tab,
		})
		_, err := writer.WriteNativeMessage(admitted, app.NativeMessageCommand{Edit: &app.EditMessageInput{}})
		require.ErrorIs(t, err, domain.ErrInvalid)
		input := app.SendMessageInput{RoomID: room, TransactionID: "storage-command", Body: "text"}
		_, err = writer.WriteNativeMessage(actor, app.NativeMessageCommand{Send: &input})
		require.ErrorIs(t, err, domain.ErrForbidden)
		invalid := input
		invalid.RoomID = uuid.Nil
		_, err = writer.WriteNativeMessage(admitted, app.NativeMessageCommand{Send: &invalid})
		require.ErrorIs(t, err, domain.ErrInvalid)
		require.ErrorIs(t, store.SetMatrixPresence(actor, "online", "", time.Second), domain.ErrForbidden)
	})
	newRequest := func(method, path, body string, sessionCookie *http.Cookie) *http.Request {
		r := httptest.NewRequestWithContext(ctx, method, "https://platform.test/_matrix/client"+path, strings.NewReader(body))
		r.Header.Set("X-Alkemio-Client", "web")
		if sessionCookie != nil {
			r.AddCookie(sessionCookie)
		}
		return r
	}
	request := func(t *testing.T, method, path, body string, sessionCookie *http.Cookie, code int) map[string]json.RawMessage {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, newRequest(method, path, body, sessionCookie))
		require.Equal(t, code, w.Code, "%s %s: %s", method, path, w.Body)
		var decoded map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &decoded))
		return decoded
	}
	memberCookie, outsiderCookie := cookie(member, memberSub), cookie(outsider, outsiderSub)
	actorID, roomID := "@"+member.String()+":platform.test", "!"+room.String()+":platform.test"
	t.Run("presence follows live connections and current chat peers", func(t *testing.T) {
		testMatrixMatrixPresence(t, pool, router, cookie, faults)
	})
	t.Run("two Cores share presence and its positions", func(t *testing.T) {
		otherPool, err := pgxpool.NewWithConfig(ctx, requestPool.Config())
		require.NoError(t, err)
		t.Cleanup(otherPool.Close)
		otherSource := pgscope.New(otherPool)
		otherStore := postgres.NewStore(otherSource, config.DefaultCorePolicy())
		otherStore.SetRegistry(registry)
		otherMatrix, err := conversationMatrixRoutes(ctx, cfg, auth, otherStore, otherSource, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.NoError(t, err)
		other := chi.NewRouter()
		otherMatrix.mount(other, logger)
		testMatrixPresenceAcrossCores(t, pool, router, forwardMatrixTestRequests(other, other, false), cookie)
	})
	t.Run("presence GET and sync agree on who is visible", func(t *testing.T) {
		testMatrixPresenceVisibilityAgrees(t, pool, router, cookie)
	})
	t.Run("the presence extension reads fifty peers in one statement", func(t *testing.T) {
		testMatrixPresenceExtension(t, pool, router, cookie)
	})
	t.Run("browser tabs share a device and resume their own sync", func(t *testing.T) {
		browser := cookie(member, memberSub)
		device := testMatrixSharedBrowserDevice(t, router, browser, actorID)
		sid, valid := middleware.VerifySessionCookie(browser.Value, sc.Key)
		require.True(t, valid)
		require.NoError(t, sc.Store.Destroy(ctx, sid, "logout"))
		request(t, http.MethodGet, "/v3/account/whoami", "", browser, http.StatusUnauthorized)
		newLogin := request(t, http.MethodGet, "/v3/account/whoami", "", cookie(member, memberSub), http.StatusOK)
		require.NotEqual(t, device, convJSONString(t, newLogin["device_id"]))
	})
	t.Run("expired browser sync state rebuilds within the same login", func(t *testing.T) {
		own := request(t, http.MethodGet, "/v3/account/whoami", "", memberCookie, http.StatusOK)
		device := convJSONString(t, own["device_id"])
		initial := request(t, http.MethodGet, "/v3/sync", "", memberCookie, http.StatusOK)
		position := convJSONString(t, initial["next_batch"])
		var key string
		var expires int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT a.state_key,(a.value->>'expires_at_unix')::bigint
FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE a.entity_id=$1 AND t.namespace='native' AND t.name='sync_delivery' AND a.value->>'device'=$2`, member, device).
			Scan(&key, &expires))
		require.WithinDuration(t, time.Now().Add(time.Hour), time.Unix(expires, 0), time.Minute)
		_, err := pool.Exec(ctx, `UPDATE entity_actor_attribute SET value=jsonb_set(value,'{expires_at_unix}','1')
WHERE entity_id=$1 AND state_key=$2 AND attribute_type_id IN (
  SELECT id FROM attribute_type WHERE namespace='native' AND name='sync_delivery'
)`, member, key)
		require.NoError(t, err)
		rebuilt := request(t, http.MethodGet, "/v3/sync?since="+url.QueryEscape(position), "", memberCookie, http.StatusOK)
		require.Contains(t, string(rebuilt["rooms"]), roomID)
		require.NotEqual(t, position, convJSONString(t, rebuilt["next_batch"]))
		require.Equal(t, own, request(t, http.MethodGet, "/v3/account/whoami", "", memberCookie, http.StatusOK))
	})
	testMatrixForumScope(t, pool, memberCookie, request)
	t.Run("Matrix recipient search uses the ordinary directory and current profiles", func(t *testing.T) {
		const path = "/v3/user_directory/search"
		const query = `{"search_term":"direct PEER","limit":1}`
		request(t, http.MethodPost, path, query, nil, http.StatusUnauthorized)
		found := request(t, http.MethodPost, path, query, memberCookie, http.StatusOK)
		require.JSONEq(t, fmt.Sprintf(`[{"user_id":"@%s:platform.test","display_name":"Direct peer"}]`, peer), string(found["results"]))
		require.JSONEq(t, "false", string(found["limited"]))
		missing := request(t, http.MethodPost, path, `{"search_term":"Nobody matches this fixture text"}`, memberCookie, http.StatusOK)
		require.JSONEq(t, "[]", string(missing["results"]))
		for _, body := range []string{`{"search_term":""}`, `{"search_term":" ","limit":1}`} {
			blank := request(t, http.MethodPost, path, body, memberCookie, http.StatusOK)
			require.JSONEq(t, "[]", string(blank["results"]))
			require.JSONEq(t, "false", string(blank["limited"]))
		}
		request(t, http.MethodPost, path, `{}`, memberCookie, http.StatusBadRequest)
		request(t, http.MethodPost, path, `{"search_term":null}`, memberCookie, http.StatusBadRequest)
		zero := request(t, http.MethodPost, path, `{"search_term":"direct peer","limit":-1}`, memberCookie, http.StatusOK)
		require.JSONEq(t, "[]", string(zero["results"]))
		require.JSONEq(t, "true", string(zero["limited"]))
	})
	t.Run("typing reaches current participants in Classic and Sliding", func(t *testing.T) {
		path := "/v3/rooms/" + url.PathEscape(roomID) + "/typing/" + url.PathEscape(actorID)
		peerCookie := cookie(peer, peerSub)
		request(t, "PUT", path, `{"typing":true}`, memberCookie, http.StatusOK)
		classic := request(t, "GET", "/v3/sync", "", peerCookie, http.StatusOK)
		require.Contains(t, string(classic["rooms"]), `"type":"m.typing"`)
		require.Contains(t, string(classic["rooms"]), `"user_ids":["`+actorID+`"]`)
		pos := convJSONString(t, classic["next_batch"])
		sliding := request(t, "POST", "/unstable/org.matrix.simplified_msc3575/sync",
			fmt.Sprintf(`{"room_subscriptions":{%q:{}},"extensions":{"typing":{"enabled":true}}}`, roomID), peerCookie, http.StatusOK)
		require.Contains(t, string(sliding["extensions"]), `"user_ids":["`+actorID+`"]`)
		request(t, "PUT", path, `{"typing":false}`, memberCookie, http.StatusOK)
		classic = request(t, "GET", "/v3/sync?since="+url.QueryEscape(pos), "", peerCookie, http.StatusOK)
		require.Contains(t, string(classic["rooms"]), `"content":{"user_ids":[]},"type":"m.typing"`)
	})
	t.Run("Sliding resumes the acknowledged position when its response is lost", func(t *testing.T) {
		const path = "/unstable/org.matrix.simplified_msc3575/sync"
		poll := func(position, connection string, limit int, want int) map[string]json.RawMessage {
			body := fmt.Sprintf(`{"conn_id":%q,"room_subscriptions":{%q:{"timeline_limit":%d}}}`, connection, roomID, limit)
			return request(t, http.MethodPost, path+"?pos="+url.QueryEscape(position), body, memberCookie, want)
		}
		first := convJSONString(t, poll("", "resume", 0, http.StatusOK)["pos"])
		second := convJSONString(t, poll(first, "resume", 1, http.StatusOK)["pos"])
		require.NotEqual(t, first, second)
		recovered := poll(first, "resume", 1, http.StatusOK)
		require.Contains(t, string(recovered["rooms"]), roomID)
		require.Contains(t, string(recovered["rooms"]), "latest")
		require.Contains(t, string(poll(first, "other", 1, http.StatusBadRequest)["errcode"]), "M_UNKNOWN_POS")

		third := convJSONString(t, poll(second, "resume", 2, http.StatusOK)["pos"])
		require.Contains(t, string(poll(first, "resume", 2, http.StatusBadRequest)["errcode"]), "M_UNKNOWN_POS")
		poll(third, "resume", 2, http.StatusOK)
	})
	testMatrixProjectedRoomWrites(t, pool, space, member, roomID, memberCookie, outsiderCookie, request, router)
	t.Run("calendar event comments", func(t *testing.T) {
		testCalendarEventCommentRoom(t, pool, space, member, memberCookie, request, router)
	})
	testMatrixSyncRoomSet(t, pool, router, space, roomID, memberCookie, request)
	metadata := convMatrixMetadata(t, router, memberCookie)
	require.Equal(t, actorID, metadata.Viewer.Matrix.UserID)
	require.Equal(t, "https://platform.test", metadata.Viewer.Matrix.SessionBaseURL)
	require.True(t, metadata.Viewer.Matrix.ExpiresAt.After(time.Now()))
	require.Equal(t, "platform.test", metadata.Config.Matrix.ServerName)
	require.Equal(t, "https://platform.test", metadata.Config.Matrix.HomeserverURL)
	require.Equal(t, metadata.Viewer.Matrix.SessionBaseURL, metadata.Config.Matrix.SessionBaseURL)
	require.Nil(t, convMatrixMetadata(t, router, nil).Viewer.Matrix)
	versions := request(t, "GET", "/versions", "", nil, http.StatusOK)
	require.JSONEq(t, `{"org.matrix.simplified_msc3575":true,"org.continuwuity.presence_v2.msc4559":true}`, string(versions["unstable_features"]))
	request(t, "GET", "/v3/sync", "", nil, 401)
	request(t, "GET", "/v3/sync?timeout=-1", "", memberCookie, 400)
	require.Equal(t, "M_INVALID_PARAM", convJSONString(t, request(t, "GET", "/v3/sync?filter=unknown", "", memberCookie, 400)["errcode"]))
	roomHistory := "/v3/rooms/" + url.PathEscape(roomID) + "/messages"
	t.Run("backward history omits the unused sync snapshot read", func(t *testing.T) {
		testMatrixBackwardHistoryStatements(t, router, newRequest("GET", roomHistory+"?dir=b&limit=1", "", memberCookie), second)
	})
	request(t, "GET", "/v3/rooms/not-a-matrix-room/messages?dir=b", "", memberCookie, 400)
	request(t, "GET", roomHistory+"?dir=b&limit=-1", "", memberCookie, 400)
	request(t, "GET", roomHistory+"?dir=sideways", "", memberCookie, 400)
	require.Contains(t, string(request(t, "GET", "/v3/account/whoami", "", memberCookie, 200)["user_id"]), actorID)
	filter := request(t, "POST", "/v3/user/"+url.PathEscape(actorID)+"/filter", `{"room":{"timeline":{"limit":1}}}`, memberCookie, 200)
	syncPath := "/v3/sync?filter=" + url.QueryEscape(convJSONString(t, filter["filter_id"]))
	late, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = late.Rollback(context.WithoutCancel(ctx))
	})
	lateBody := "committed after the sync snapshot"
	third, err := convInsertImportedEvent(ctx, late, room, member, 1002, "text", &lateBody)
	require.NoError(t, err)

	initial := request(t, "GET", syncPath, "", memberCookie, 200)
	require.NotContains(t, string(initial["rooms"]), third.String())
	next := convJSONString(t, initial["next_batch"])
	var joined struct {
		Join map[string]struct {
			Timeline struct {
				Prev    string `json:"prev_batch"`
				Limited bool   `json:"limited"`
				Events  []struct {
					EventID string         `json:"event_id"`
					Content map[string]any `json:"content"`
				} `json:"events"`
			} `json:"timeline"`
		} `json:"join"`
	}
	require.NoError(t, json.Unmarshal(initial["rooms"], &joined))
	timeline := joined.Join[roomID].Timeline
	require.NotEmpty(t, timeline.Prev)
	require.Len(t, timeline.Events, 1)
	require.Contains(t, timeline.Events[0].EventID, second.String())
	require.Contains(t, string(initial["rooms"]), "!"+directRoom.String()+":platform.test")
	require.Contains(t, string(initial["rooms"]), `"displayname":"Direct peer"`)
	checkAccountData := func(accountData json.RawMessage, direct string, cookie *http.Cookie) {
		t.Helper()
		rules := request(t, "GET", "/v3/pushrules/", "", cookie, http.StatusOK)
		require.Contains(t, string(rules["global"]), `".m.rule.room_one_to_one"`)
		type pushRule struct {
			RuleID  string `json:"rule_id"`
			Actions []any  `json:"actions"`
		}
		var global struct{ Override []pushRule }
		require.NoError(t, json.Unmarshal(rules["global"], &global))
		tombstone := slices.IndexFunc(global.Override, func(rule pushRule) bool { return rule.RuleID == ".m.rule.tombstone" })
		require.NotEqual(t, -1, tombstone)
		require.Equal(t, []any{"notify", map[string]any{"set_tweak": "highlight"}}, global.Override[tombstone].Actions, "a tombstone highlights, as in the spec")
		content, err := json.Marshal(rules)
		require.NoError(t, err)
		want := fmt.Sprintf(`{"events":[{"type":"m.direct","content":%s},{"type":"m.push_rules","content":%s}]}`, direct, content)
		require.JSONEq(t, want, string(accountData))
	}
	checkAccountData(initial["account_data"], fmt.Sprintf(`{"@%s:platform.test":["!%s:platform.test"]}`, peer, directRoom), memberCookie)
	checkAccountData(request(t, "GET", "/v3/sync", "", outsiderCookie, http.StatusOK)["account_data"], `{}`, outsiderCookie)
	t.Run("m.direct stays computed after client account data writes", func(t *testing.T) {
		path := "/v3/user/" + url.PathEscape(actorID) + "/account_data/m.direct"
		peerID := "@" + peer.String() + ":platform.test"
		wantRooms := fmt.Sprintf(`["!%s:platform.test"]`, directRoom)
		checkDirect := func() {
			direct := request(t, http.MethodGet, path, "", memberCookie, http.StatusOK)
			require.Len(t, direct, 1)
			require.JSONEq(t, wantRooms, string(direct[peerID]))
		}
		checkDirect()
		require.Empty(t, request(t, http.MethodPut, path, `{}`, memberCookie, http.StatusOK))
		checkDirect()
		require.Empty(t, request(t, http.MethodPut, path, fmt.Sprintf(`{%q:[%q]}`, peerID, roomID), memberCookie, http.StatusOK))
		checkDirect()
		request(t, http.MethodGet, path, "", outsiderCookie, http.StatusForbidden)
		request(t, http.MethodPut, path, `{}`, outsiderCookie, http.StatusForbidden)
	})
	require.Contains(t, string(initial["rooms"]), `"redacted_because"`)
	messagesPath := "/v3/rooms/" + url.PathEscape(roomID) + "/messages"
	forwardPath := messagesPath + "?dir=f&limit=1"
	forward := request(t, "GET", forwardPath, "", memberCookie, 200)
	require.Contains(t, string(forward["chunk"]), first.String())
	require.NotContains(t, string(forward["chunk"]), second.String())
	continued := forwardPath + "&from=" + url.QueryEscape(convJSONString(t, forward["end"]))
	forward = request(t, "GET", continued, "", memberCookie, 200)
	require.Contains(t, string(forward["chunk"]), second.String())
	require.NotContains(t, forward, "end")
	request(t, "GET", continued, "", outsiderCookie, 400)
	firstPage := request(t, "GET", messagesPath+"?dir=b&limit=1", "", memberCookie, 200)
	require.Contains(t, string(firstPage["chunk"]), second.String())
	require.NotEmpty(t, convJSONString(t, firstPage["end"]))
	historyPath := messagesPath + "?dir=b&limit=1&from=" + url.QueryEscape(timeline.Prev)
	history := request(t, "GET", historyPath, "", memberCookie, 200)
	require.Contains(t, string(history["chunk"]), first.String())
	require.NotContains(t, string(history["chunk"]), second.String())
	request(t, "GET", historyPath, "", outsiderCookie, 400)
	request(t, "GET", "/v3/rooms/"+url.PathEscape(roomID)+"/messages?dir=b&limit=1", "", outsiderCookie, http.StatusForbidden)
	require.NotContains(t, string(request(t, "GET", "/v3/sync", "", outsiderCookie, 200)["rooms"]), roomID)

	require.NoError(t, late.Commit(ctx))
	for _, from := range []string{timeline.Prev, next} {
		forward = request(t, "GET", forwardPath+"&from="+url.QueryEscape(from), "", memberCookie, 200)
		require.Contains(t, string(forward["chunk"]), third.String())
		require.NotContains(t, string(forward["chunk"]), second.String())
		require.NotContains(t, forward, "end")
	}
	incremental := request(t, "GET", syncPath+"&since="+url.QueryEscape(next), "", memberCookie, 200)
	require.Contains(t, string(incremental["rooms"]), third.String())
	require.NotContains(t, string(incremental["rooms"]), second.String())
	clear(joined.Join)
	require.NoError(t, json.Unmarshal(incremental["rooms"], &joined))
	window := joined.Join[roomID].Timeline
	require.False(t, window.Limited)
	require.NotEmpty(t, window.Prev, "Element needs a cursor to cache even a short timeline")
	history = request(t, "GET", messagesPath+"?dir=b&limit=1&from="+url.QueryEscape(window.Prev), "", memberCookie, 200)
	require.Contains(t, string(history["chunk"]), second.String())
	require.NotContains(t, string(history["chunk"]), third.String())
	t.Run("forward history handles the head, zero limit and an old cluster", func(t *testing.T) {
		for _, path := range []string{
			forwardPath + "&from=" + url.QueryEscape(window.Prev),
			messagesPath + "?dir=f&limit=0",
		} {
			empty := request(t, http.MethodGet, path, "", memberCookie, http.StatusOK)
			require.JSONEq(t, "[]", string(empty["chunk"]))
			require.NotContains(t, empty, "end")
		}

		// A restored homeserver can retain its signing key across database clusters.
		raw, err := json.Marshal(struct {
			Kind     string                   `json:"k"`
			Position app.ConversationSnapshot `json:"v"`
		}{"snapshot", app.ConversationSnapshot{SystemIdentifier: 0, Timeline: 1, Snapshot: "8:8:"}})
		require.NoError(t, err)
		mac := hmac.New(sha256.New, devtoken.DecodeKey(cfg.Matrix.Sync.TokenKey))
		mac.Write(raw)
		stale := base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
		rejected := request(t, http.MethodGet, forwardPath+"&from="+url.QueryEscape(stale), "", memberCookie, http.StatusBadRequest)
		require.Equal(t, "M_INVALID_PARAM", convJSONString(t, rejected["errcode"]))
		require.Equal(t, "history snapshot", convJSONString(t, rejected["error"]))
	})
	quietSince := convJSONString(t, incremental["next_batch"])
	quiet := request(t, "GET", syncPath+"&timeout=50&since="+url.QueryEscape(quietSince), "", memberCookie, 200)
	require.NotContains(t, string(quiet["rooms"]), third.String())
	require.JSONEq(t, `{"join":{},"leave":{},"invite":{}}`, string(quiet["rooms"]))
	t.Run("a disconnected client receives no sync position", func(t *testing.T) {
		wait, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		path := syncPath + "&timeout=900&since=" + url.QueryEscape(convJSONString(t, quiet["next_batch"]))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, newRequest("GET", path, "", memberCookie).WithContext(wait))
		require.ErrorIs(t, wait.Err(), context.DeadlineExceeded)
		require.Empty(t, response.Body.String())
	})

	t.Run("imported media resolves only its direct room occurrence", func(t *testing.T) {
		testMatrixDirectMedia(t, pool, room, member, peer, memberCookie, request)
	})

	sendPath := "/v3/rooms/" + url.PathEscape(roomID) + "/send/m.room.message/"
	text := `{"msgtype":"m.text","body":"sent from another session"}`
	peerCookie := cookie(peer, peerSub)
	request(t, "PUT", sendPath+"outside", text, outsiderCookie, 403)
	request(t, "PUT", sendPath+"missing-json", `{"msgtype":`, memberCookie, 400)
	request(t, "PUT", sendPath+"bad-format", `{"msgtype":"m.text","body":"rejected","format":"unknown","formatted_body":"bad"}`, memberCookie, 400)
	request(t, "PUT", sendPath+"bad-mention", `{"msgtype":"m.text","body":"rejected","m.mentions":{"user_ids":["invalid"]}}`, memberCookie, 400)
	directText := convImportedText(t, pool, directRoom, peer, 1003, "private direct history")
	setContact := func(mode string) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
			VALUES($1,'user','contact',ROW('string',NULL,NULL,$2::text)::authz_scalar)
			ON CONFLICT (entity_id, fact_id) DO UPDATE SET value=EXCLUDED.value`, peer, mode)
		require.NoError(t, err)
	}
	setContact("nobody")
	directPath := "/v3/rooms/" + url.PathEscape("!"+directRoom.String()+":platform.test") + "/send/m.room.message/"
	directReaction := strings.Replace(directPath, "/m.room.message/", "/m.reaction/", 1)
	directAnnotation := fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$%s","key":"👍"}}`, directText)
	request(t, "PUT", directReaction+"contact-opt-out", directAnnotation, memberCookie, http.StatusForbidden)
	request(t, "PUT", directPath+"contact-opt-out", text, memberCookie, 403)
	request(t, "PUT", directPath+"contact-opt-out-reply", fmt.Sprintf(
		`{"msgtype":"m.text","body":"rejected","m.relates_to":{"m.in_reply_to":{"event_id":"$%s"}}}`, directText), memberCookie, 403)
	setContact("any_registered")
	request(t, "PUT", directReaction+"contact-opt-in", directAnnotation, memberCookie, http.StatusOK)
	var directReactions int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND relation_id=$2 AND relation_kind='reaction'`,
		directRoom, directText).Scan(&directReactions))
	require.Equal(t, 1, directReactions)
	directBefore := request(t, "GET", "/v3/sync", "", peerCookie, 200)
	directSent := request(t, "PUT", directPath+"contact-opt-in", text, memberCookie, 200)
	directEvent := convJSONString(t, directSent["event_id"])
	directRetry := request(t, "PUT", directPath+"contact-opt-in", text, memberCookie, 200)
	require.Equal(t, directEvent, convJSONString(t, directRetry["event_id"]))
	directAfter := request(t, "GET", "/v3/sync?since="+url.QueryEscape(convJSONString(t, directBefore["next_batch"])), "", peerCookie, 200)
	require.Equal(t, 1, strings.Count(string(directAfter["rooms"]), directEvent))
	request(t, "PUT", sendPath+"cross-room", fmt.Sprintf(
		`{"msgtype":"m.text","body":"rejected","m.relates_to":{"m.in_reply_to":{"event_id":"$%s"}}}`, directText), memberCookie, 403)
	fallbackError := request(t, "PUT", sendPath+"fallback", fmt.Sprintf(
		`{"msgtype":"m.text","body":"rejected","m.relates_to":{"m.in_reply_to":{"event_id":"$%s"},"is_falling_back":false}}`, second), memberCookie, 400)
	require.Equal(t, "M_INVALID_PARAM", convJSONString(t, fallbackError["errcode"]))
	request(t, "PUT", sendPath+"bad-target", `{"msgtype":"m.text","body":"rejected","m.relates_to":{"m.in_reply_to":{"event_id":"broken"}}}`, memberCookie, 400)
	sent := request(t, "PUT", sendPath+"once", text, peerCookie, 200)
	event := convJSONString(t, sent["event_id"])
	replay := request(t, "PUT", sendPath+"once", text, peerCookie, 200)
	require.Equal(t, event, convJSONString(t, replay["event_id"]))
	request(t, "PUT", sendPath+"once", `{"msgtype":"m.text","body":"changed"}`, peerCookie, 400)
	from := convJSONString(t, quiet["next_batch"])
	visibleSend := request(t, "GET", syncPath+"&since="+url.QueryEscape(from), "", memberCookie, 200)
	require.Contains(t, string(visibleSend["rooms"]), event)
	require.Contains(t, string(visibleSend["rooms"]), "sent from another session")
	peerBeforeReply := request(t, "GET", "/v3/sync", "", peerCookie, 200)
	reply := fmt.Sprintf(`{"msgtype":"m.text","body":"rich reply","format":"org.matrix.custom.html","formatted_body":"<strong>rich reply</strong>","m.relates_to":{"m.in_reply_to":{"event_id":%q}}}`, event)
	replied := request(t, "PUT", sendPath+"reply", reply, memberCookie, 200)
	replyID := convJSONString(t, replied["event_id"])
	afterSend := convJSONString(t, peerBeforeReply["next_batch"])
	visibleReply := request(t, "GET", "/v3/sync?since="+url.QueryEscape(afterSend), "", peerCookie, 200)
	require.NoError(t, json.Unmarshal(visibleReply["rooms"], &joined))
	replyEvents := joined.Join[roomID].Timeline.Events
	require.Len(t, replyEvents, 1)
	require.Equal(t, replyID, replyEvents[0].EventID)
	require.Equal(t, "<strong>rich reply</strong>", replyEvents[0].Content["formatted_body"])
	require.Equal(t, map[string]any{"m.in_reply_to": map[string]any{"event_id": event}},
		replyEvents[0].Content["m.relates_to"])
	large := fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, strings.Repeat("x", app.NativeEventMaxBytes))
	request(t, "PUT", sendPath+"large", large, peerCookie, 413)
	var root, target *uuid.UUID
	var inserted int
	require.NoError(t, pool.QueryRow(ctx, `SELECT reply_root_id, relation_id
		FROM message WHERE id=$1`, uuid.MustParse(strings.TrimPrefix(replyID, "$"))).Scan(&root, &target))
	require.Nil(t, root)
	require.Equal(t, uuid.MustParse(strings.TrimPrefix(event, "$")), *target)
	require.NoError(t, pool.QueryRow(ctx, `SELECT message_count FROM room WHERE id=$1`, room).Scan(&inserted))
	require.Equal(t, 2, inserted, "only the two new messages change the synthetic room counter")

	t.Run("threads and reactions work through the mounted Matrix routes", func(t *testing.T) {
		room := convRoom(t, pool, member, peer, false)
		path := "/v3/rooms/" + url.PathEscape("!"+room.String()+":platform.test")
		messages := path + "/send/m.room.message/"
		root := convJSONString(t, request(t, "PUT", messages+"root", text, memberCookie, http.StatusOK)["event_id"])
		first := fmt.Sprintf(`{"msgtype":"m.text","body":"first thread answer","m.relates_to":{"rel_type":"m.thread","event_id":%q}}`, root)
		reply := convJSONString(t, request(t, "PUT", messages+"thread-first", first, peerCookie, http.StatusOK)["event_id"])
		fallback := fmt.Sprintf(`{"msgtype":"m.text","body":"second thread answer","m.relates_to":{"rel_type":"m.thread","event_id":%q,"is_falling_back":true,"m.in_reply_to":{"event_id":%q}}}`, root, reply)
		nested := convJSONString(t, request(t, "PUT", messages+"thread-nested", fallback, memberCookie, http.StatusOK)["event_id"])
		var storedRoot, target uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT reply_root_id, relation_id FROM message WHERE id=$1`,
			uuid.MustParse(strings.TrimPrefix(nested, "$"))).Scan(&storedRoot, &target))
		require.Equal(t, uuid.MustParse(strings.TrimPrefix(root, "$")), storedRoot)
		require.Equal(t, uuid.MustParse(strings.TrimPrefix(reply, "$")), target)

		readPath := strings.Replace(path, "/v3/", "/v1/", 1)
		threads := request(t, "GET", readPath+"/threads?include=all", "", memberCookie, http.StatusOK)
		require.Contains(t, string(threads["chunk"]), root)
		require.Contains(t, string(threads["chunk"]), nested)
		members := request(t, "GET", readPath+"/relations/"+url.PathEscape(root)+"/m.thread", "", peerCookie, http.StatusOK)
		require.Contains(t, string(members["chunk"]), reply)
		require.Contains(t, string(members["chunk"]), nested)
		rootEvent := request(t, "GET", path+"/event/"+url.PathEscape(root), "", peerCookie, http.StatusOK)
		require.Equal(t, root, convJSONString(t, rootEvent["event_id"]))
		contextPage := request(t, "GET", path+"/context/"+url.PathEscape(reply)+"?limit=0", "", peerCookie, http.StatusOK)
		require.Contains(t, string(contextPage["event"]), reply)
		fromReply := url.QueryEscape(convJSONString(t, contextPage["end"]))
		newer := request(t, "GET", readPath+"/relations/"+url.PathEscape(root)+"/m.thread?dir=f&from="+fromReply,
			"", peerCookie, http.StatusOK)
		var afterReply []struct {
			EventID string `json:"event_id"`
		}
		require.NoError(t, json.Unmarshal(newer["chunk"], &afterReply))
		require.Len(t, afterReply, 1)
		require.Equal(t, nested, afterReply[0].EventID)

		annotation := fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":"👍"}}`, root)
		react := path + "/send/m.reaction/react-once"
		duplicate := convConcurrentSendPair(t, router, pool, [2]*http.Request{
			newRequest(http.MethodPut, react, annotation, peerCookie), newRequest(http.MethodPut, react, annotation, peerCookie),
		}, faults)
		require.Equal(t, duplicate[0], duplicate[1])
		reaction := "$" + duplicate[0].String()
		existing := request(t, "PUT", path+"/send/m.reaction/new-transaction", annotation, peerCookie, http.StatusBadRequest)
		require.Equal(t, "M_DUPLICATE_ANNOTATION", convJSONString(t, existing["errcode"]))
		tooLong := fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":%q}}`, root, strings.Repeat("👍", 501))
		require.Equal(t, "Aggregation key is too long: 501 characters, maximum is 500",
			convJSONString(t, request(t, "PUT", path+"/send/m.reaction/long-key", tooLong, peerCookie, http.StatusBadRequest)["error"]))
		secondAnnotation := fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":"👋"}}`, root)
		secondReaction := convJSONString(t, request(t, "PUT", path+"/send/m.reaction/react-again", secondAnnotation, peerCookie, http.StatusOK)["event_id"])
		annotations := readPath + "/relations/" + url.PathEscape(root) + "/m.annotation"
		chunk := request(t, "GET", annotations, "", memberCookie, http.StatusOK)
		require.Contains(t, string(chunk["chunk"]), reaction)
		request(t, "PUT", path+"/redact/"+url.PathEscape(reaction)+"/undo-react", "{}", peerCookie, http.StatusOK)
		request(t, "PUT", path+"/redact/"+url.PathEscape(secondReaction)+"/undo-react", "{}", peerCookie, http.StatusOK)
		chunk = request(t, "GET", annotations, "", memberCookie, http.StatusOK)
		require.NotContains(t, string(chunk["chunk"]), reaction)
		require.NotContains(t, string(chunk["chunk"]), secondReaction)
		restored := request(t, "PUT", path+"/send/m.reaction/react-after-removal", annotation, peerCookie, http.StatusOK)
		require.NotEqual(t, reaction, convJSONString(t, restored["event_id"]))
	})

	t.Run("content keys Core does not read reach the other client as sent", func(t *testing.T) {
		room := convRoom(t, pool, member, peer, false)
		path := "/v3/rooms/" + url.PathEscape("!"+room.String()+":platform.test")
		previews := `[{"matrix:matched_url":"https://example.com"}]`
		// Element Web 1.12.37 bundles URL previews (MSC4095) into every message with a link, edits included.
		link := `{"msgtype":"m.text","body":"see https://example.com for details","m.mentions":{},"m.url_previews":` + previews + `}`
		id := convJSONString(t, request(t, "PUT", path+"/send/m.room.message/link", link, memberCookie, http.StatusOK)["event_id"])
		edit := fmt.Sprintf(`{"msgtype":"m.text","body":"* see https://example.com","m.new_content":{"msgtype":"m.text","body":"see https://example.com","m.mentions":{},"m.url_previews":%s},"m.mentions":{},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, previews, id)
		editID := convJSONString(t, request(t, "PUT", path+"/send/m.room.message/link-edit", edit, memberCookie, http.StatusOK)["event_id"])
		var sent, edited struct {
			Body       string          `json:"body"`
			Previews   json.RawMessage `json:"m.url_previews"`
			NewContent struct {
				Previews json.RawMessage `json:"m.url_previews"`
			} `json:"m.new_content"`
		}
		require.NoError(t, json.Unmarshal(request(t, "GET", path+"/event/"+url.PathEscape(id), "", peerCookie, http.StatusOK)["content"], &sent))
		require.Equal(t, "see https://example.com for details", sent.Body)
		require.JSONEq(t, previews, string(sent.Previews))
		require.NoError(t, json.Unmarshal(request(t, "GET", path+"/event/"+url.PathEscape(editID), "", peerCookie, http.StatusOK)["content"], &edited))
		require.JSONEq(t, previews, string(edited.NewContent.Previews))
		require.Nil(t, edited.Previews, "the edit's fallback carries no keys of its own")
		// A custom emoji reaction (MSC4027) keeps its shortcode.
		emoji := fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":"mxc://platform.test/party"},"com.beeper.reaction.shortcode":":party:"}`, id)
		reaction := convJSONString(t, request(t, "PUT", path+"/send/m.reaction/emoji", emoji, peerCookie, http.StatusOK)["event_id"])
		var reacted map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(request(t, "GET", path+"/event/"+url.PathEscape(reaction), "", memberCookie, http.StatusOK)["content"], &reacted))
		require.JSONEq(t, `":party:"`, string(reacted["com.beeper.reaction.shortcode"]))
		// Element sends /me as m.emote, its edit included; bots send m.notice.
		emote := convJSONString(t, request(t, "PUT", path+"/send/m.room.message/emote", `{"msgtype":"m.emote","body":"waves","m.mentions":{}}`, memberCookie, http.StatusOK)["event_id"])
		notice := convJSONString(t, request(t, "PUT", path+"/send/m.room.message/notice", `{"msgtype":"m.notice","body":"Build passed"}`, memberCookie, http.StatusOK)["event_id"])
		emoteEdit := convJSONString(t, request(t, "PUT", path+"/send/m.room.message/emote-edit", fmt.Sprintf(`{"msgtype":"m.emote","body":"* waves again","m.new_content":{"msgtype":"m.emote","body":"waves again","m.mentions":{}},"m.mentions":{},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, emote), memberCookie, http.StatusOK)["event_id"])
		msgtype := func(event string) (string, string) {
			var typed struct {
				MsgType    string `json:"msgtype"`
				NewContent struct {
					MsgType string `json:"msgtype"`
				} `json:"m.new_content"`
			}
			require.NoError(t, json.Unmarshal(request(t, "GET", path+"/event/"+url.PathEscape(event), "", peerCookie, http.StatusOK)["content"], &typed))
			return typed.MsgType, typed.NewContent.MsgType
		}
		got, _ := msgtype(emote)
		require.Equal(t, "m.emote", got)
		got, _ = msgtype(notice)
		require.Equal(t, "m.notice", got)
		got, replaced := msgtype(emoteEdit)
		require.Equal(t, [2]string{"m.emote", "m.emote"}, [2]string{got, replaced})
	})

	t.Run("content the database cannot store is the client's error", func(t *testing.T) {
		path := "/v3/rooms/" + url.PathEscape("!"+convRoom(t, pool, member, peer, false).String()+":platform.test")
		refused := request(t, "PUT", path+"/send/m.room.message/unstorable", `{"msgtype":"m.text","body":"hi","org.example.note":"\ud83d"}`, memberCookie, http.StatusBadRequest)
		require.Equal(t, "M_BAD_JSON", convJSONString(t, refused["errcode"]))
		refused = request(t, "PUT", path+"/send/m.room.message/unstorable", `{"msgtype":"m.text","body":"hi\u0000"}`, memberCookie, http.StatusBadRequest)
		require.Equal(t, "M_INVALID_PARAM", convJSONString(t, refused["errcode"]))
		request(t, "PUT", path+"/send/m.room.message/unstorable", `{"msgtype":"m.text","body":"hi","org.example.note":"\ud83d\ude00 C:\\u0000"}`, memberCookie, http.StatusOK)
	})

	t.Run("redaction keeps the room summary current", func(t *testing.T) {
		room := convRoom(t, pool, member, peer, false)
		path := "/v3/rooms/" + url.PathEscape("!"+room.String()+":platform.test")
		send := func(transaction string) (string, *int64) {
			t.Helper()
			response := request(t, http.MethodPut, path+"/send/m.room.message/"+transaction, text, memberCookie, http.StatusOK)
			event := convJSONString(t, response["event_id"])
			var timestamp int64
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT origin_server_ts FROM message WHERE id=$1`,
				uuid.MustParse(strings.TrimPrefix(event, "$"))).Scan(&timestamp))
			return event, &timestamp
		}
		assertSummary := func(wantCount int, wantTimestamp *int64) {
			t.Helper()
			var count int
			var timestamp *int64
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT message_count,(extract(epoch FROM last_message_at)*1000)::bigint
 FROM room WHERE id=$1`, room).Scan(&count, &timestamp))
			require.Equal(t, wantCount, count)
			require.Equal(t, wantTimestamp, timestamp)
		}
		older, _ := send("older")
		middle, middleTime := send("middle")
		latest, latestTime := send("latest")
		assertSummary(3, latestTime)
		removeOlder := path + "/redact/" + url.PathEscape(older) + "/"
		removed := request(t, http.MethodPut, removeOlder+"first", "{}", memberCookie, http.StatusOK)
		replayed := request(t, http.MethodPut, removeOlder+"first", "{}", memberCookie, http.StatusOK)
		require.Equal(t, removed["event_id"], replayed["event_id"])
		request(t, http.MethodPut, removeOlder+"again", "{}", memberCookie, http.StatusOK)
		assertSummary(2, latestTime)

		removeLatest := path + "/redact/" + url.PathEscape(latest) + "/latest"
		defer faults.query.Store(nil)
		for _, query := range []string{"RecordNativeMessageRedaction", "RefreshNativeRoomLastMessage"} {
			faults.query.Store(&query)
			request(t, http.MethodPut, removeLatest, "{}", memberCookie, http.StatusInternalServerError)
			faults.query.Store(nil)
			assertSummary(2, latestTime)
			current := request(t, http.MethodGet, path+"/event/"+url.PathEscape(latest), "", memberCookie, http.StatusOK)
			require.Contains(t, string(current["content"]), "sent from another session")
		}
		request(t, http.MethodPut, removeLatest, "{}", memberCookie, http.StatusOK)
		assertSummary(1, middleTime)
		request(t, http.MethodPut, path+"/redact/"+url.PathEscape(middle)+"/last", "{}", memberCookie, http.StatusOK)
		assertSummary(0, nil)
	})

	t.Run("concurrent sends use stored event identity", func(t *testing.T) {
		concurrentRoom := convRoom(t, pool, member, peer, false)
		anchor := convImportedText(t, pool, concurrentRoom, peer, time.Now().Add(5*time.Minute).UnixMilli(), "clock anchor")
		path := "/v3/rooms/" + url.PathEscape("!"+concurrentRoom.String()+":platform.test") + "/send/m.room.message/"
		pair := func(first, second string) [2]*http.Request {
			return [2]*http.Request{
				newRequest(http.MethodPut, path+first, text, peerCookie),
				newRequest(http.MethodPut, path+second, text, peerCookie),
			}
		}
		firstPair := convConcurrentSendPair(t, router, pool, pair("first", "second"), faults)
		require.NotEqual(t, firstPair[0], firstPair[1])
		repeated := convConcurrentSendPair(t, router, pool, pair("same", "same"), faults)
		require.Equal(t, repeated[0], repeated[1])
		request(t, http.MethodPut, path+"same", `{"msgtype":"m.text","body":"changed"}`, peerCookie, http.StatusBadRequest)

		var ids []uuid.UUID
		var timestamps []int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY origin_server_ts),array_agg(origin_server_ts ORDER BY origin_server_ts)
 FROM message WHERE scope_id=$1 AND id<>$2`, concurrentRoom, anchor).Scan(&ids, &timestamps))
		require.ElementsMatch(t, []uuid.UUID{firstPair[0], firstPair[1], repeated[0]}, ids)
		require.IsIncreasing(t, timestamps)
		var count int
		var lastTimestamp int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT message_count,(extract(epoch FROM last_message_at)*1000)::bigint
 FROM room WHERE id=$1`, concurrentRoom).Scan(&count, &lastTimestamp))
		require.Equal(t, len(ids), count)
		require.Equal(t, timestamps[len(timestamps)-1], lastTimestamp)
	})

	reset := request(t, "GET", syncPath+"&since=unknown", "", memberCookie, 200)
	require.Contains(t, string(reset["rooms"]), `"limited":true`)
	beforeRevocation := convJSONString(t, reset["next_batch"])

	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, member, room)
		return err
	}))
	afterRevocation := request(t, "GET", syncPath+"&since="+url.QueryEscape(beforeRevocation), "", memberCookie, 200)
	var afterRooms struct {
		Join  map[string]json.RawMessage `json:"join"`
		Leave map[string]json.RawMessage `json:"leave"`
	}
	require.NoError(t, json.Unmarshal(afterRevocation["rooms"], &afterRooms))
	require.NotContains(t, afterRooms.Join, roomID)
	require.Contains(t, afterRooms.Leave, roomID)
	require.Contains(t, string(afterRooms.Leave[roomID]), `"membership":"leave"`)
	require.Contains(t, string(afterRooms.Leave[roomID]), `"state_key":"`+actorID+`"`)
	request(t, "GET", historyPath, "", memberCookie, http.StatusForbidden)
	request(t, "PUT", sendPath+"new-after-revocation", text, memberCookie, 403)
	replayedReply := request(t, "PUT", sendPath+"reply", reply, memberCookie, 200)
	require.Equal(t, replyID, convJSONString(t, replayedReply["event_id"]))

	t.Run("database interruption publishes no response or partial send", func(t *testing.T) {
		failRequest := func(query, method, path, body, forbiddenField string) {
			t.Helper()
			faults.query.Store(&query)
			defer faults.query.Store(nil)
			result := request(t, method, path, body, peerCookie, http.StatusInternalServerError)
			require.Equal(t, "M_UNKNOWN", convJSONString(t, result["errcode"]))
			require.NotContains(t, result, forbiddenField)
		}
		for _, query := range []string{
			"NativeSyncConversationSnapshot", "NativeProjectedNodes", "NativeSyncConversationRooms",
			"NativeSyncConversationTimeline", "NativeMatrixPreferences",
			"ReadMatrixRoomMarkers", "NativeSyncUnread", "NativeRosterCandidates", "ReadNativeRosterHolders",
			"CreateMatrixDelivery",
		} {
			failRequest(query, "GET", "/v3/sync", "", "next_batch")
		}
		beforeFault := request(t, "GET", "/v3/sync", "", peerCookie, http.StatusOK)
		incremental := "/v3/sync?since=" + url.QueryEscape(convJSONString(t, beforeFault["next_batch"]))
		failRequest("NativeSyncConversationLeaves", "GET", incremental, "", "next_batch")
		failRequest("ReadMatrixDelivery", "GET", incremental, "", "next_batch")
		_, err := pool.Exec(ctx, `UPDATE entity_actor_attribute a SET updated_at=now()-make_interval(secs=>$2)
 FROM attribute_type k WHERE a.attribute_type_id=k.id AND k.namespace='native' AND k.name='sync_delivery' AND a.actor_id=$1`,
			peer, (app.MatrixDeliveryRefreshInterval + time.Second).Seconds())
		require.NoError(t, err)
		failRequest("UpdateMatrixDelivery", "GET", incremental, "", "next_batch")
		failRequest("NativeSyncConversationTimeline", "GET", roomHistory+"?dir=b", "", "chunk")
		v3room := "/v3/rooms/" + url.PathEscape(roomID)
		v1room := "/v1/rooms/" + url.PathEscape(roomID)
		anchor := url.PathEscape(event)
		failRequest("NativeSyncThreadRoots", "GET", v1room+"/threads?include=all", "", "chunk")
		failRequest("NativeSyncParticipatedThreadRoots", "GET", v1room+"/threads?include=participated", "", "chunk")
		failRequest("NativeSyncEventRelations", "GET", v1room+"/relations/"+anchor, "", "chunk")
		failRequest("NativeSyncEventRelationChain", "GET", v1room+"/relations/"+anchor+"?recurse=true", "", "chunk")
		inside := convJSONString(t, request(t, "PUT", strings.Replace(sendPath, "/m.room.message/", "/m.reaction/", 1)+"fault-anchor",
			fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":"👍"}}`, event), peerCookie, http.StatusOK)["event_id"])
		failRequest("NativeSyncEventRelationTree", "GET", v1room+"/relations/"+url.PathEscape(inside)+"?recurse=true", "", "chunk")
		failRequest("NativeSyncConversationEventPosition", "GET", v3room+"/event/"+anchor, "", "event_id")
		failRequest("NativeSyncConversationNeighbors", "GET", v3room+"/context/"+anchor, "", "event")
		failRequest("NativeSyncRelationBundles", "GET", v3room+"/event/"+anchor, "", "event_id")
		failRequest("LeaveNativeConversation", "POST", v3room+"/leave", "{}", "room_id")
		afterFailedLeave := request(t, "GET", "/v3/sync", "", peerCookie, http.StatusOK)
		require.Contains(t, string(afterFailedLeave["rooms"]), roomID)
		group := fmt.Sprintf(`{"invite":[%q],"name":"No partial room"}`, actorID)
		direct := fmt.Sprintf(`{"is_direct":true,"invite":[%q]}`, actorID)
		var roomsBefore, roomsAfter int
		const countConversationEntities = `SELECT count(*) FROM entity e JOIN entity parent ON parent.id=e.parent_id
 WHERE e.entity_type='room' AND parent.entity_type='messaging'`
		require.NoError(t, pool.QueryRow(ctx, countConversationEntities).Scan(&roomsBefore))
		for _, query := range []string{"CheckConversationCreation", "InsertConversationRoom", "GrantConversationParticipants"} {
			failRequest(query, "POST", "/v3/createRoom", group, "room_id")
		}
		failRequest("FindDirectConversation", "POST", "/v3/createRoom", direct, "room_id")
		require.NoError(t, pool.QueryRow(ctx, countConversationEntities).Scan(&roomsAfter))
		require.Equal(t, roomsBefore, roomsAfter, "a storage failure must roll back room and entity creation")
		directID := "!" + directRoom.String() + ":platform.test"
		request(t, "POST", "/v3/rooms/"+url.PathEscape(directID)+"/leave", "{}", peerCookie, http.StatusOK)
		failRequest("GrantConversationParticipants", "POST", "/v3/createRoom", direct, "room_id")
		stillLeft := request(t, "GET", "/v3/sync", "", peerCookie, http.StatusOK)
		require.NotContains(t, string(stillLeft["account_data"]), directID)
		rejoined := request(t, "POST", "/v3/createRoom", direct, peerCookie, http.StatusOK)
		require.Equal(t, directID, convJSONString(t, rejoined["room_id"]))
		var beforeCount int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1`, room).Scan(&beforeCount))
		for _, query := range []string{"SetMessageIdentity", "NativeMessageIdentityMatches", "NativeMessageRetry", "NativeMessageSendAllowed", "InsertNativeMessage", "RecordNativeMessageText"} {
			path := sendPath + "storage-refusal-" + query
			failRequest(query, "PUT", path, text, "event_id")
			var total int
			require.NoError(t, pool.QueryRow(ctx, `SELECT message_count FROM room WHERE id=$1`, room).Scan(&total))
			require.Equal(t, 2, total)
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1`, room).Scan(&total))
			require.Equal(t, beforeCount, total)
		}
		readBefore := request(t, "GET", "/v3/sync", "", peerCookie, 200)
		retried := request(t, "PUT", sendPath+"storage-refusal-RecordNativeMessageText", text, peerCookie, 200)
		committed := convJSONString(t, retried["event_id"])
		after := request(t, "GET", "/v3/sync?since="+url.QueryEscape(convJSONString(t, readBefore["next_batch"])), "", peerCookie, 200)
		require.Equal(t, 1, strings.Count(string(after["rooms"]), committed))
	})

	t.Run("preferences are private actor and device state", func(t *testing.T) {
		path := "/v3/user/" + url.PathEscape(actorID) + "/account_data/"
		peerPath := "/v3/user/" + url.PathEscape("@"+peer.String()+":platform.test") + "/account_data/"
		device := convJSONString(t, request(t, "GET", "/v3/account/whoami", "", memberCookie, http.StatusOK)["device_id"])
		localNotifications := "org.matrix.msc3890.local_notification_settings."
		standardEmoji := `{"recent_emoji":[{"emoji":"👍","total":3}]}`
		legacyEmoji := `{"recent_emoji":[["👍",3]]}`

		request(t, "PUT", path+"im.vector.web.settings", `{"theme":"dark"}`, memberCookie, http.StatusOK)
		request(t, "PUT", path+"im.vector.setting.breadcrumbs", `{"recent_rooms":["`+roomID+`"]}`, memberCookie, http.StatusOK)
		request(t, "PUT", path+"io.element.recent_emoji", legacyEmoji, memberCookie, http.StatusOK)
		request(t, "PUT", path+localNotifications+url.PathEscape(device), `{"is_silenced":true}`, memberCookie, http.StatusOK)

		standard := request(t, "GET", path+"m.recent_emoji", "", memberCookie, http.StatusOK)
		body, err := json.Marshal(standard)
		require.NoError(t, err)
		require.JSONEq(t, standardEmoji, string(body))
		request(t, "GET", peerPath+"m.recent_emoji", "", peerCookie, http.StatusNotFound)
		request(t, "GET", path+"m.recent_emoji", "", peerCookie, http.StatusForbidden)
		request(t, "PUT", path+localNotifications+"wrong-device", `{"is_silenced":true}`, memberCookie, http.StatusNotFound)

		testChatFoldersPreference(t, path, request, memberCookie, peerCookie)

		initial := request(t, "GET", "/v3/sync", "", memberCookie, http.StatusOK)
		for _, typ := range []string{"m.recent_emoji", "io.element.recent_emoji", "im.vector.web.settings", "im.vector.setting.breadcrumbs", "io.alkemio.chat_folders", localNotifications + device} {
			require.Contains(t, string(initial["account_data"]), typ)
		}
		peerInitial := request(t, "GET", "/v3/sync", "", peerCookie, http.StatusOK)
		require.NotContains(t, string(peerInitial["account_data"]), localNotifications)
		require.NotContains(t, string(peerInitial["account_data"]), "m.recent_emoji")
		require.NotContains(t, string(peerInitial["account_data"]), "io.alkemio.chat_folders")
		var stray int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message m JOIN attribute_type t ON t.id=m.kind_id
 WHERE t.namespace='native' AND t.name IN ('breadcrumbs','web_settings','recent_emoji','device_notifications','chat_folders')`).Scan(&stray))
		require.Zero(t, stray)
	})

	t.Run("leaving a conversation removes only the caller's credential", func(t *testing.T) {
		leavingRoom := convRoom(t, pool, member, peer, false)
		wireID := "!" + leavingRoom.String() + ":platform.test"
		before := request(t, "GET", "/v3/sync", "", memberCookie, http.StatusOK)
		require.Contains(t, string(before["rooms"]), wireID)
		peerBefore := request(t, "GET", "/v3/sync", "", peerCookie, http.StatusOK)

		urlPath := "/v3/rooms/" + url.PathEscape(wireID) + "/leave"
		request(t, "POST", urlPath, "{}", outsiderCookie, http.StatusForbidden)
		request(t, "POST", urlPath, "{}", memberCookie, http.StatusOK)
		var caller, other int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE actor_id=$2),
 count(*) FILTER (WHERE actor_id=$3) FROM credential WHERE resource_id=$1`,
			leavingRoom, member, peer).Scan(&caller, &other))
		require.Zero(t, caller)
		require.Equal(t, 1, other)

		after := request(t, "GET", "/v3/sync?since="+url.QueryEscape(convJSONString(t, before["next_batch"])), "", memberCookie, http.StatusOK)
		var rooms struct {
			Join  map[string]json.RawMessage
			Leave map[string]struct {
				Timeline struct {
					Events []map[string]json.RawMessage
				}
			}
		}
		require.NoError(t, json.Unmarshal(after["rooms"], &rooms))
		require.NotContains(t, rooms.Join, wireID)
		require.Contains(t, rooms.Leave, wireID)
		events := rooms.Leave[wireID].Timeline.Events
		require.Len(t, events, 1)
		require.Equal(t, "m.room.member", convJSONString(t, events[0]["type"]))
		require.Equal(t, actorID, convJSONString(t, events[0]["state_key"]))
		require.Equal(t, actorID, convJSONString(t, events[0]["sender"]))
		require.JSONEq(t, `{"membership":"leave"}`, string(events[0]["content"]))
		eventID := convJSONString(t, events[0]["event_id"])

		peer := request(t, "GET", "/v3/sync?since="+url.QueryEscape(convJSONString(t, peerBefore["next_batch"])), "", peerCookie, http.StatusOK)
		require.Contains(t, string(peer["rooms"]), wireID)
		require.Contains(t, string(peer["rooms"]), eventID)
		initial := request(t, "GET", "/v3/sync", "", memberCookie, http.StatusOK)
		require.NotContains(t, string(initial["rooms"]), wireID)
		continued := request(t, "GET", "/v3/sync?since="+url.QueryEscape(convJSONString(t, after["next_batch"])), "", memberCookie, http.StatusOK)
		require.NotContains(t, string(continued["rooms"]), wireID)
	})

	t.Run("the mounted moderation routes update the room and its members", func(t *testing.T) {
		ids := matrixclient.MatrixIDs{Server: "platform.test"}
		created := request(t, http.MethodPost, "/v3/createRoom",
			fmt.Sprintf(`{"name":"Moderation fixture","invite":[%q]}`, ids.User(peer)), memberCookie, http.StatusOK)
		room := convJSONString(t, created["room_id"])
		path := "/v3/rooms/" + url.PathEscape(room)
		target := fmt.Sprintf(`{"user_id":%q}`, ids.User(outsider))
		request(t, http.MethodPut, path+"/state/m.room.name", `{"name":"Renamed group"}`, peerCookie, http.StatusForbidden)
		request(t, http.MethodPut, path+"/state/m.room.name", `{"name":"Renamed group"}`, memberCookie, http.StatusOK)
		request(t, http.MethodPost, path+"/invite", target, memberCookie, http.StatusOK)
		initial := request(t, http.MethodGet, "/v3/sync", "", outsiderCookie, http.StatusOK)
		require.Contains(t, string(initial["rooms"]), `"name":"Renamed group"`)
		request(t, http.MethodPost, path+"/kick", target, memberCookie, http.StatusOK)
		after := request(t, http.MethodGet, "/v3/sync?since="+url.QueryEscape(convJSONString(t, initial["next_batch"])), "", outsiderCookie, http.StatusOK)
		var rooms struct {
			Leave map[string]json.RawMessage
		}
		require.NoError(t, json.Unmarshal(after["rooms"], &rooms))
		departure := string(rooms.Leave[room])
		require.Contains(t, departure, fmt.Sprintf(`"sender":%q`, ids.User(member)))
		require.Contains(t, departure, fmt.Sprintf(`"state_key":%q`, ids.User(outsider)))
	})

	t.Run("an admitted sync completes and logout blocks the next request", func(t *testing.T) {
		last := request(t, "GET", "/v3/sync", "", peerCookie, 200)
		position := convJSONString(t, last["next_batch"])
		blocked, err := pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = blocked.Rollback(ctx) })
		_, err = blocked.Exec(ctx, `LOCK TABLE message IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		response := httptest.NewRecorder()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			router.ServeHTTP(response, newRequest("GET", "/v3/sync?timeout=50&since="+url.QueryEscape(position), "", peerCookie))
		}()
		require.Eventually(t, func() bool {
			var waiting bool
			err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database()
				AND wait_event_type='Lock'
				AND (query LIKE '%NativeSyncConversationTimeline%' OR query LIKE '%NativeSyncConversationLeaves%' OR query LIKE '%NativeSyncChangedRooms%'
				 OR query LIKE '%NativeSyncConversationRooms%' OR query LIKE '%NativeProjectedNodes%' OR query LIKE '%NativeRosterCandidates%'
				 OR query LIKE '%NativeSyncConversationScope%'))`).Scan(&waiting)
			return err == nil && waiting
		}, 2*time.Second, 10*time.Millisecond)
		sid, valid := middleware.VerifySessionCookie(peerCookie.Value, sc.Key)
		require.True(t, valid)
		require.NoError(t, sc.Store.Destroy(ctx, sid, "logout"))
		require.NoError(t, blocked.Rollback(ctx))
		select {
		case <-finished:
			require.Equal(t, http.StatusOK, response.Code)
			require.Contains(t, response.Body.String(), "next_batch")
			request(t, http.MethodGet, "/v3/sync", "", peerCookie, http.StatusUnauthorized)
		case <-time.After(2 * time.Second):
			t.Fatal("admitted sync did not finish")
		}
	})
	t.Run("live message writers advance a future room tail and a read marker takes no timeline slot", func(t *testing.T) {
		room := convRoom(t, pool, member, peer, false)
		future := time.Now().Add(time.Hour).UnixMilli()
		anchor := convImportedText(t, pool, room, member, future, "future fixture tail")
		ids := matrixclient.MatrixIDs{Server: "platform.test"}
		path := "/v3/rooms/" + url.PathEscape(ids.Room(room))
		session := cookie(member, memberSub)
		request(t, http.MethodPut, path+"/send/m.room.message/future-timestamp", `{"msgtype":"m.text","body":"after tail"}`, session, http.StatusOK)
		marker := fmt.Sprintf(`{"m.fully_read":%q}`, matrixclient.Event(anchor))
		request(t, http.MethodPost, path+"/read_markers", marker, session, http.StatusOK)
		request(t, http.MethodPost, path+"/leave", "{}", session, http.StatusOK)
		var times []int64
		var xids int
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(origin_server_ts ORDER BY origin_server_ts), count(tx)
 FROM message WHERE scope_id=$1`, room).Scan(&times, &xids))
		require.Equal(t, []int64{future, future + 1, future + 2}, times)
		require.Equal(t, 3, xids)
		var markedAt int64
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT target_ts FROM read_marker WHERE room_id=$1 AND reader_id=$2
 AND kind='fully_read'`, room, member).Scan(&markedAt))
		require.Equal(t, future, markedAt, "the marker holds its target's time")
	})
	t.Run("calling state and timeline survive normal and disconnected hangup", func(t *testing.T) {
		callConfig := *cfg
		callConfig.Matrix.Calling.LiveKitServiceURL = "https://calls.test/livekit/jwt"
		matrix, err := conversationMatrixRoutes(t.Context(), &callConfig, auth, store, source, redis, core, bearer, nil, noHubOrigins{}, logger)
		require.NoError(t, err)
		private := chi.NewRouter()
		matrix.mount(private, logger)
		served := forwardMatrixTestRequests(private, private, false)
		callRoom := convRoom(t, pool, member, peer, false)
		testMountedMatrixCall(t, pool, served, matrixclient.MatrixIDs{Server: cfg.Matrix.ServerName}, callRoom, member,
			cookie(member, memberSub), cookie(peer, peerSub))
	})
	t.Run("room history honors requested page sizes within the history cap", func(t *testing.T) {
		testMatrixRoomHistoryPageSizes(t, pool, member, peer, memberCookie, request)
	})
	t.Run("thread and relation lists equal the reads they replaced", func(t *testing.T) {
		testMatrixThreadAndRelationPages(t, pool, router, member, peer, func(path string) *http.Request {
			return newRequest(http.MethodGet, path, "", memberCookie)
		})
	})
	t.Run("a redaction removes the relations below the redacted event", func(t *testing.T) {
		// The peer signed out above; a new session of theirs writes here.
		testMatrixRedactionRemovesRelationsBelow(t, pool, router, member, peer, memberCookie, cookie(peer, peerSub), request,
			func(path string) *http.Request { return newRequest(http.MethodGet, path, "", memberCookie) })
	})
}

func testMatrixRoomHistoryPageSizes(t *testing.T, pool *pgxpool.Pool, member, peer uuid.UUID,
	memberCookie *http.Cookie, request convMatrixRequest,
) {
	t.Helper()
	ctx := t.Context()
	historyRoom := convRoom(t, pool, member, peer, false)
	path := "/v3/rooms/" + url.PathEscape("!"+historyRoom.String()+":platform.test") + "/messages"
	body := "history fixture"
	ids := make([]uuid.UUID, 1005)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for i := range ids {
			id, err := convInsertImportedEvent(ctx, tx, historyRoom, member, int64(i+1), "text", &body)
			if err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	}))
	read := func(query string, count int, first, last uuid.UUID) string {
		t.Helper()
		page := request(t, http.MethodGet, path+query, "", memberCookie, http.StatusOK)
		var events []struct {
			ID string `json:"event_id"`
		}
		require.NoError(t, json.Unmarshal(page["chunk"], &events))
		require.Len(t, events, count)
		require.Equal(t, matrixclient.Event(first), events[0].ID)
		require.Equal(t, matrixclient.Event(last), events[len(events)-1].ID)
		if end, ok := page["end"]; ok {
			return convJSONString(t, end)
		}
		return ""
	}
	back := read("?dir=b&limit=200", 200, ids[1004], ids[805])
	require.NotEmpty(t, back)
	read("?dir=b&limit=200&from="+url.QueryEscape(back), 200, ids[804], ids[605])
	forward := read("?dir=f&limit=200", 200, ids[0], ids[199])
	require.NotEmpty(t, forward)
	read("?dir=f&limit=200&from="+url.QueryEscape(forward), 200, ids[200], ids[399])
	// A limit above the page maximum of 500 is served as a full page of 500 with the continuation token, never refused.
	capped := read("?dir=b&limit=1200", 500, ids[1004], ids[505])
	require.NotEmpty(t, capped)
	second := read("?dir=b&limit=1200&from="+url.QueryEscape(capped), 500, ids[504], ids[5])
	require.NotEmpty(t, second)
	require.Empty(t, read("?dir=b&limit=1200&from="+url.QueryEscape(second), 5, ids[4], ids[0]))
}

type convPresenceRequest func(method, path, body string, status int) map[string]json.RawMessage

func testMatrixSharedBrowserDevice(t *testing.T, router http.Handler, cookie *http.Cookie, actorID string) string {
	t.Helper()
	const syncPath = "/v3/sync"
	const whoami = "/v3/account/whoami"
	request := func(path string) map[string]json.RawMessage {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://platform.test/_matrix/client"+path, nil)
		req.Header.Set("X-Alkemio-Client", "web")
		req.AddCookie(cookie)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, "%s: %s", path, res.Body)
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		return body
	}
	identity := request(whoami)
	require.Equal(t, actorID, convJSONString(t, identity["user_id"]))
	device := convJSONString(t, identity["device_id"])
	require.NotEmpty(t, device)
	// Every tab and app start of one session is admitted to the same device.
	require.Equal(t, identity, request(whoami))
	firstSince := convJSONString(t, request(syncPath)["next_batch"])
	secondSince := convJSONString(t, request(syncPath)["next_batch"])
	require.NotEqual(t, firstSince, secondSince)
	firstNext := request(syncPath + "?since=" + url.QueryEscape(firstSince))
	secondNext := request(syncPath + "?since=" + url.QueryEscape(secondSince))
	require.JSONEq(t, `{"join":{},"leave":{},"invite":{}}`, string(firstNext["rooms"]))
	require.JSONEq(t, `{"join":{},"leave":{},"invite":{}}`, string(secondNext["rooms"]))
	return device
}

func testMatrixMatrixPresence(t *testing.T, pool *pgxpool.Pool, router http.Handler, cookie func(uuid.UUID, uuid.UUID) *http.Cookie, faults *convStorageFaults) {
	t.Helper()
	ctx := t.Context()
	actor, sub := convOtherActor(t, pool, "presence-sender", "Presence sender")
	peer, peerSub := convOtherActor(t, pool, "presence-peer", "Presence peer")
	publicReader, publicSub := convOtherActor(t, pool, "presence-reader", "Public reader")
	room := convRoom(t, pool, actor, peer, true)
	ids := matrixclient.MatrixIDs{Server: "platform.test"}
	actorID := ids.User(actor)
	var sample convRequestSample
	client := func(sessionCookie *http.Cookie) convPresenceRequest {
		return func(method, path, body string, status int) map[string]json.RawMessage {
			t.Helper()
			sample = convRequestSample{}
			started := time.Now()
			r := httptest.NewRequestWithContext(context.WithValue(ctx, convRequestSampleKey{}, &sample), method, "https://platform.test/_matrix/client"+path, strings.NewReader(body))
			r.Header.Set("X-Alkemio-Client", "web")
			r.AddCookie(sessionCookie)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			sample.elapsed, sample.bytes = time.Since(started), w.Body.Len()
			require.Equal(t, status, w.Code, "%s %s: %s", method, path, w.Body)
			var decoded map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &decoded))
			return decoded
		}
	}
	actorCookie := cookie(actor, sub)
	active, second := client(actorCookie), client(actorCookie)
	observe, unrelated := client(cookie(peer, peerSub)), client(cookie(publicReader, publicSub))
	presence := func(page map[string]json.RawMessage) map[string]any {
		t.Helper()
		var response struct {
			Events []struct {
				Type    string         `json:"type"`
				Sender  string         `json:"sender"`
				Content map[string]any `json:"content"`
			} `json:"events"`
		}
		require.NoError(t, json.Unmarshal(page["presence"], &response))
		for _, event := range response.Events {
			if event.Sender == actorID {
				require.Equal(t, "m.presence", event.Type)
				return event.Content
			}
		}
		return nil
	}
	const syncPath = "/v3/sync?set_presence="
	peerSync := syncPath + "offline&filter=" + url.QueryEscape(`{"room":{"state":{"lazy_load_members":true}}}`)
	view := func() map[string]json.RawMessage {
		return observe(http.MethodGet, peerSync, "", http.StatusOK)
	}
	setting := "/v3/user/" + url.PathEscape(actorID) + "/account_data/io.alkemio.chat.presence"
	statusPath := "/v3/presence/" + url.PathEscape(actorID) + "/status"
	active(http.MethodPut, setting, `{"show_online":true}`, http.StatusOK)
	active(http.MethodGet, syncPath+"unknown", "", http.StatusBadRequest)
	first := active(http.MethodGet, syncPath+"online", "", http.StatusOK)
	idle := second(http.MethodGet, syncPath+"org.continuwuity.presence_v2.msc4532.idle", "", http.StatusOK)
	active(http.MethodPut, statusPath, `{"presence":"org.continuwuity.presence_v2.msc4532.active","org.continuwuity.presence_v2.msc4532.status":{"msg":"In a workshop"}}`, http.StatusOK)
	unrelated(http.MethodPut, statusPath, `{"presence":"offline"}`, http.StatusForbidden)
	testMatrixPresenceStatusFailures(t, pool, faults, actor, active, statusPath, setting)
	fault := "NativeMatrixPeerPresence"
	faults.query.Store(&fault)
	t.Cleanup(func() { faults.query.Store(nil) })
	failedSync := observe(http.MethodGet, peerSync, "", http.StatusInternalServerError)
	faults.query.Store(nil)
	require.Equal(t, "M_UNKNOWN", convJSONString(t, failedSync["errcode"]))
	require.NotContains(t, failedSync, "next_batch", "failed presence never advances the snapshot")
	visible := view()
	require.Equal(t, "online", presence(visible)["presence"])
	require.Equal(t, "In a workshop", presence(visible)["status_msg"])
	status := func(client convPresenceRequest) map[string]any {
		t.Helper()
		body, err := json.Marshal(client(http.MethodGet, statusPath, "", http.StatusOK))
		require.NoError(t, err)
		var content map[string]any
		require.NoError(t, json.Unmarshal(body, &content))
		return content
	}
	for _, client := range []convPresenceRequest{active, observe} {
		content := status(client)
		require.Equal(t, 1, sample.presenceReads)
		t.Logf("presence GET: %d SQL sends", sample.sends)
		require.GreaterOrEqual(t, content["last_active_ago"], float64(0))
		delete(content, "last_active_ago")
		require.Equal(t, map[string]any{"presence": "online", "currently_active": true, "status_msg": "In a workshop",
			"org.continuwuity.presence_v2.msc4532.status": map[string]any{"msg": "In a workshop"}}, content)
	}
	testMatrixPresenceStatusRefusals(t, ids, faults, observe, unrelated, statusPath)
	next := convJSONString(t, visible["next_batch"])
	quiet := observe(http.MethodGet, peerSync+"&since="+url.QueryEscape(next), "", http.StatusOK)
	require.Empty(t, presence(quiet), "an unchanged poll sends no peer presence")
	require.Equal(t, 1, sample.presenceReads, "current peers are read in one batch")
	require.Zero(t, sample.deliveryWrites, "an unchanged poll does not refresh its delivery early")
	t.Logf("presence idle direct-room sync: %d bytes, %d SQL sends (%d peer presence reads), %s", sample.bytes, sample.sends, sample.presenceReads, sample.elapsed)
	active(http.MethodPut, statusPath, `{"presence":"online","status_msg":"Back shortly"}`, http.StatusOK)
	changed := observe(http.MethodGet, peerSync+"&timeout=1000&since="+url.QueryEscape(convJSONString(t, quiet["next_batch"])), "", http.StatusOK)
	require.Equal(t, "Back shortly", presence(changed)["status_msg"])
	require.JSONEq(t, `{"join":{},"leave":{},"invite":{}}`, string(changed["rooms"]))
	require.Equal(t, 1, sample.presenceReads, "a presence-only change already committed before the poll returns from the first read")
	idleSince := convJSONString(t, idle["next_batch"])
	second(http.MethodGet, syncPath+"offline&since="+url.QueryEscape(idleSince), "", http.StatusOK)
	require.Equal(t, "online", presence(view())["presence"], "three-state input is per connection")
	second(http.MethodGet, syncPath+"unavailable", "", http.StatusOK)
	activeSince := convJSONString(t, first["next_batch"])
	active(http.MethodGet, syncPath+"offline&since="+url.QueryEscape(activeSince), "", http.StatusOK)
	require.Equal(t, "unavailable", presence(view())["presence"], "only the other live connection remains idle, MSC4532's idle being unavailable")

	active(http.MethodPut, statusPath, `{"presence":"online"}`, http.StatusOK)
	shown := presence(view())
	require.NotContains(t, shown, "status_msg", "omitted text clears the stored message")
	active(http.MethodPut, setting, `{"show_online":false}`, http.StatusOK)
	hidden := presence(view())
	require.Equal(t, "offline", hidden["presence"])
	require.NotContains(t, hidden, "status_msg")
	require.NotContains(t, hidden, "currently_active")
	require.NotContains(t, hidden, "last_active_ago")
	require.Equal(t, map[string]any{"presence": "offline"}, status(observe), "a hidden actor reads as offline")
	active(http.MethodPut, setting, `{"show_online":true}`, http.StatusOK)
	active(http.MethodGet, syncPath+"online", "", http.StatusOK)
	require.Equal(t, "online", presence(view())["presence"])
	_, err := pool.Exec(ctx, `UPDATE entity_actor_attribute a SET updated_at=now()-interval '2 minutes'
 FROM attribute_type k WHERE a.actor_id=$1 AND a.attribute_type_id=k.id AND k.namespace='native' AND k.name='sync_delivery'`, actor)
	require.NoError(t, err)
	require.Equal(t, "offline", presence(view())["presence"], "expired sync activity no longer contributes")
	const sliding = "/unstable/org.matrix.simplified_msc3575/sync"
	bad := active(http.MethodPost, sliding, `{"set_presence":"busy"}`, http.StatusBadRequest)
	require.Equal(t, "M_INVALID_PARAM", convJSONString(t, bad["errcode"]))
	ss := active(http.MethodPost, sliding+"?set_presence=offline",
		`{"conn_id":"presence","set_presence":"org.continuwuity.presence_v2.msc4532.busy"}`, http.StatusOK)
	require.NotContains(t, string(ss["extensions"]), "presence", "without the extension Sliding only takes the activity input")
	require.Equal(t, "unavailable", presence(view())["presence"], "the Sliding body sets the shared activity, MSC4532's busy being unavailable")
	active(http.MethodPost, sliding+"?pos="+url.QueryEscape(convJSONString(t, ss["pos"])),
		`{"conn_id":"presence","set_presence":"offline"}`, http.StatusOK)
	require.Equal(t, "offline", presence(view())["presence"])

	var publicRoom uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var post uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',id,NULL,'Presence public post',p_created_by=>$1),'text'
 FROM entity WHERE entity_type='forum_category' ORDER BY id LIMIT 1 RETURNING id`, actor).Scan(&post); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'public')::authz_scalar
 WHERE fact_id='discussion_privacy' AND entity_id=$1`, post); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Presence public room',p_created_by=>$2),'comments') RETURNING id`, post, actor).Scan(&publicRoom)
	}))
	convImportedText(t, pool, publicRoom, actor, 1000, "public presence fixture")
	requestRoom := "&io.alkemio.rooms=" + url.QueryEscape(ids.Room(publicRoom))
	active(http.MethodGet, syncPath+"online"+requestRoom, "", http.StatusOK)
	public := unrelated(http.MethodGet, syncPath+"online"+requestRoom, "", http.StatusOK)
	require.Contains(t, string(public["rooms"]), ids.Room(publicRoom))
	require.Empty(t, presence(public), "public content READ reveals no presence")
	unrelated(http.MethodGet, statusPath, "", http.StatusForbidden)
	shared := convRoom(t, pool, actor, publicReader, false)
	unrelated(http.MethodGet, statusPath, "", http.StatusOK)
	_, err = pool.Exec(ctx, `INSERT INTO message(kind_id,scope_id,sender_id,state_key,payload,origin_server_ts)
 SELECT id,$1,$2,$3::uuid::text,jsonb_build_object('membership','ban','refs',jsonb_build_object('actors',jsonb_build_array(),'subjects',jsonb_build_array())),1000
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='member'`, shared, actor, publicReader)
	require.NoError(t, err)
	unrelated(http.MethodGet, statusPath, "", http.StatusForbidden) // the ban counts although the credential is still there

	leave := "/v3/rooms/" + url.PathEscape(ids.Room(room)) + "/leave"
	active(http.MethodPost, leave, `{}`, http.StatusOK)
	remaining := view()
	require.Contains(t, string(remaining["rooms"]), ids.Room(room))
	require.Empty(t, presence(remaining), "an old direct pair does not reveal the departed peer’s presence")
	testMatrixPresenceWritesDuringWaitingSync(t, ctx, router, actorCookie, syncPath, statusPath, setting)
}

// A presence or show-online PUT made while the same device's sync is waiting does not supersede that sync. The
// waiting sync asks for a different presence mode than the one stored, so it must save its delivery when it returns.
func testMatrixPresenceWritesDuringWaitingSync(t *testing.T, ctx context.Context, router http.Handler, cookie *http.Cookie,
	syncPath, statusPath, setting string,
) {
	t.Helper()
	send := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, "https://platform.test/_matrix/client"+path, strings.NewReader(body))
		r.Header.Set("X-Alkemio-Client", "web")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	next := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		return convJSONString(t, body["next_batch"])
	}
	since := next(send(http.MethodGet, syncPath+"online", ""))
	for _, step := range []struct{ mode, method, path, body string }{
		{"unavailable", http.MethodPut, statusPath, `{"presence":"offline","status_msg":"Concurrent"}`},
		{"online", http.MethodPut, setting, `{"show_online":false}`},
		{"unavailable", http.MethodPut, statusPath, `{"presence":"unavailable","status_msg":"Back soon"}`},
		{"online", http.MethodPut, setting, `{"show_online":true}`},
	} {
		waiting := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			waiting <- send(http.MethodGet, syncPath+step.mode+"&timeout=1000&since="+url.QueryEscape(since), "")
		}()
		time.Sleep(200 * time.Millisecond) // the waiting sync has read its delivery
		require.Equal(t, http.StatusOK, send(step.method, step.path, step.body).Code)
		select {
		case w := <-waiting:
			since = next(w)
		case <-time.After(5 * time.Second):
			t.Fatal("the waiting sync did not return")
		}
	}
}

// An actor who shares no conversation with the caller gets the answer of an actor who does not exist.
func testMatrixPresenceStatusRefusals(t *testing.T, ids matrixclient.MatrixIDs, faults *convStorageFaults,
	peer, unrelated convPresenceRequest, statusPath string,
) {
	t.Helper()
	path := func(user string) string { return "/v3/presence/" + url.PathEscape(user) + "/status" }
	refused := unrelated(http.MethodGet, statusPath, "", http.StatusForbidden)
	require.Equal(t, "M_FORBIDDEN", convJSONString(t, refused["errcode"]))
	require.Equal(t, refused, unrelated(http.MethodGet, path(ids.User(uuid.New())), "", http.StatusForbidden))
	for _, user := range []string{"nobody", "@nobody:" + ids.Server, "@" + uuid.NewString() + ":elsewhere.test"} {
		malformed := peer(http.MethodGet, path(user), "", http.StatusBadRequest)
		require.Equal(t, "M_INVALID_PARAM", convJSONString(t, malformed["errcode"]), user)
	}
	access := "MatrixPresenceVisible"
	faults.query.Store(&access)
	defer faults.query.Store(nil)
	failed := peer(http.MethodGet, statusPath, "", http.StatusInternalServerError)
	require.Equal(t, "M_UNKNOWN", convJSONString(t, failed["errcode"]))
}

// A client whose requests alternate between two Cores is told of every change once.
func testMatrixPresenceAcrossCores(t *testing.T, pool *pgxpool.Pool, podA, podB http.Handler, cookie func(uuid.UUID, uuid.UUID) *http.Cookie) {
	t.Helper()
	actor, sub := convOtherActor(t, pool, "pods-sender", "Pods sender")
	viewer, viewerSub := convOtherActor(t, pool, "pods-viewer", "Pods viewer")
	convRoom(t, pool, actor, viewer, true)
	actorID := (matrixclient.MatrixIDs{Server: "platform.test"}).User(actor)
	client := func(sessionCookie *http.Cookie) func(pod http.Handler, method, path, body string) map[string]json.RawMessage {
		return func(pod http.Handler, method, path, body string) map[string]json.RawMessage {
			t.Helper()
			r := httptest.NewRequestWithContext(t.Context(), method, "https://platform.test/_matrix/client"+path, strings.NewReader(body))
			r.Header.Set("X-Alkemio-Client", "web")
			r.AddCookie(sessionCookie)
			w := httptest.NewRecorder()
			pod.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body)
			var decoded map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &decoded))
			return decoded
		}
	}
	act, view := client(cookie(actor, sub)), client(cookie(viewer, viewerSub))
	statusPath := "/v3/presence/" + url.PathEscape(actorID) + "/status"
	received := func(events json.RawMessage) []string {
		t.Helper()
		var section struct {
			Events []struct {
				Sender  string
				Content struct {
					Presence string
					Status   string `json:"status_msg"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(events, &section))
		var out []string
		for _, event := range section.Events {
			if event.Sender == actorID {
				out = append(out, event.Content.Presence+" "+event.Content.Status)
			}
		}
		return out
	}
	const extension = "org.continuwuity.presence_v2.msc4559.presence"
	updated := func(extensions json.RawMessage) []string {
		t.Helper()
		var section map[string]struct {
			UserIDs map[string]struct {
				Presence string
				Status   struct{ Msg string }
			} `json:"user_ids"`
		}
		require.NoError(t, json.Unmarshal(extensions, &section))
		update, ok := section[extension].UserIDs[actorID]
		if !ok {
			return nil
		}
		return []string{cmp.Or(update.Presence, "offline") + " " + update.Status.Msg}
	}
	classicSince, slidingPos := "", ""
	classic := func(pod http.Handler) []string {
		t.Helper()
		body := view(pod, http.MethodGet, "/v3/sync?since="+url.QueryEscape(classicSince), "")
		classicSince = convJSONString(t, body["next_batch"])
		return received(body["presence"])
	}
	sliding := func(pod http.Handler) []string {
		t.Helper()
		body := view(pod, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync?pos="+url.QueryEscape(slidingPos),
			`{"lists":{"all":{"ranges":[[0,9]]}},"extensions":{"`+extension+`":{"enabled":true}}}`)
		slidingPos = convJSONString(t, body["pos"])
		return updated(body["extensions"])
	}
	for _, step := range []struct {
		served, first, second http.Handler
		method, path, body    string
		classic, sliding      []string
	}{
		// MSC4559 sends a user who is offline without a status to nobody.
		{podB, podA, podB, http.MethodGet, statusPath, "", []string{"offline "}, nil},
		{podB, podB, podA, http.MethodGet, "/v3/sync?set_presence=online", "", []string{"online "}, []string{"online "}},
		{podA, podB, podA, http.MethodPut, statusPath, `{"presence":"online","status_msg":"On pod A"}`, []string{"online On pod A"}, []string{"online On pod A"}},
		{podB, podA, podB, http.MethodPut, statusPath, `{"presence":"unavailable","status_msg":"On pod B"}`, []string{"unavailable On pod B"}, []string{"unavailable On pod B"}},
	} {
		act(step.served, step.method, step.path, step.body)
		for name, sync := range map[string]func(http.Handler) []string{"classic": classic, "sliding": sliding} {
			want := map[string][]string{"classic": step.classic, "sliding": step.sliding}[name]
			require.Equal(t, want, sync(step.first), "%s misses nothing", name)
			require.Empty(t, sync(step.second), "%s resends nothing", name)
			require.Empty(t, sync(step.first), "%s resends nothing", name)
		}
		seen := func(pod http.Handler) string {
			content := view(pod, http.MethodGet, statusPath, "")
			return string(content["presence"]) + string(content["status_msg"])
		}
		require.Equal(t, seen(podA), seen(podB), "both Cores show the same")
	}
}

// The GET and sync find who is visible with different statements. They agree for each kind of room member: seen while a
// current member of a shared conversation, and no longer once the member left, was banned, their credential expired or
// they became inactive (here a disabled virtual contributor, who keeps the credential).
func testMatrixPresenceVisibilityAgrees(t *testing.T, pool *pgxpool.Pool, router http.Handler, cookie func(uuid.UUID, uuid.UUID) *http.Cookie) {
	t.Helper()
	ctx := t.Context()
	ids := matrixclient.MatrixIDs{Server: "platform.test"}
	do := func(session *http.Cookie, method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, "https://platform.test/_matrix/client"+path, strings.NewReader("{}"))
		r.Header.Set("X-Alkemio-Client", "web")
		r.AddCookie(session)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	viewer, viewerSub := convOtherActor(t, pool, "agree-viewer", "Agree viewer")
	session := cookie(viewer, viewerSub)
	members := map[string]uuid.UUID{"self": viewer}
	var leaver *http.Cookie
	for _, name := range []string{"joined", "left", "banned", "expired", "unrelated"} {
		actor, sub := convOtherActor(t, pool, "agree-"+name, "Agree "+name)
		members[name] = actor
		if name == "left" {
			leaver = cookie(actor, sub)
		}
	}
	var agent uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH vc AS (
 SELECT create_entity_with_profile('virtual_contributor',(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),
 'agree-vc','Agree VC',NULL,NULL,$1) AS id
) INSERT INTO agent(id,kind,status,entity_type) SELECT id,'vc','ready','virtual_contributor' FROM vc RETURNING id`, viewer).Scan(&agent))
	members["inactive"] = agent
	group := convRoom(t, pool, viewer, members["joined"], false)
	for _, name := range []string{"left", "banned", "expired", "inactive"} {
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 SELECT $1,$2,'member',entity_type,'room' FROM entity WHERE id=$1`, members[name], group)
		require.NoError(t, err)
	}
	agree := func(visible ...string) {
		t.Helper()
		sync := do(session, http.MethodGet, "/v3/sync")
		require.Equal(t, http.StatusOK, sync.Code, sync.Body)
		var body struct {
			Presence struct{ Events []struct{ Sender string } }
		}
		require.NoError(t, json.Unmarshal(sync.Body.Bytes(), &body))
		synced := map[string]bool{}
		for _, event := range body.Presence.Events {
			synced[event.Sender] = true
		}
		for name, actor := range members {
			status := do(session, http.MethodGet, "/v3/presence/"+url.PathEscape(ids.User(actor))+"/status").Code
			require.Equal(t, status == http.StatusOK, synced[ids.User(actor)], "%s: the GET answers %d", name, status)
			require.Equal(t, slices.Contains(visible, name), synced[ids.User(actor)], name)
		}
	}
	agree("self", "joined", "left", "banned", "expired", "inactive")

	left := do(leaver, http.MethodPost, "/v3/rooms/"+url.PathEscape(ids.Room(group))+"/leave")
	require.Equal(t, http.StatusOK, left.Code, left.Body)
	_, err := pool.Exec(ctx, `INSERT INTO message(kind_id,scope_id,sender_id,state_key,payload,origin_server_ts)
 SELECT id,$1,$2,$3::uuid::text,jsonb_build_object('membership','ban','refs',jsonb_build_object('actors',jsonb_build_array(),'subjects',jsonb_build_array())),1000
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='member'`, group, viewer, members["banned"])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE credential SET expires_at=now()-interval '1 minute' WHERE actor_id=$1 AND resource_id=$2`, members["expired"], group)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE agent SET status='disabled' WHERE id=$1`, agent)
	require.NoError(t, err)
	agree("self", "joined")
}

// With the presence extension a sliding sync of fifty peers sends one statement more than without, however long it waits.
func testMatrixPresenceExtension(t *testing.T, pool *pgxpool.Pool, router http.Handler, cookie func(uuid.UUID, uuid.UUID) *http.Cookie) {
	t.Helper()
	const peers = 50
	viewer, viewerSub := convOtherActor(t, pool, "presence-viewer", "Presence viewer")
	group := convRoom(t, pool, viewer, convPresencePeer(t, pool, 0), false)
	for n := 1; n < peers; n++ {
		peer := convPresencePeer(t, pool, n)
		if n%2 == 0 {
			convRoom(t, pool, viewer, peer, true)
			continue
		}
		_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type) VALUES($1,$2,'member','user','room')`, peer, group)
		require.NoError(t, err)
	}
	// Every peer has two live connections, ten older ones and a status text.
	_, err := pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value,updated_at)
 SELECT u.actor_id,u.actor_id,t.id,CASE t.name WHEN 'sync_delivery' THEN gen_random_uuid()::text ELSE '' END,
  CASE t.name WHEN 'sync_delivery' THEN '{"protocol":"classic","device":"phone","client_conn_id":"","rooms":[],"presence":"online"}'
   ELSE '{"status_msg":"In a workshop"}' END::jsonb,
  CASE WHEN n<=2 THEN now() ELSE now()-interval '1 hour' END
 FROM (SELECT DISTINCT actor_id FROM credential WHERE resource_type='room' AND actor_id<>$1
   AND resource_id IN (SELECT resource_id FROM credential WHERE actor_id=$1 AND resource_type='room')) u
 CROSS JOIN attribute_type t CROSS JOIN generate_series(1,12) n
 WHERE t.namespace='native' AND t.kind='actor_state' AND (t.name='sync_delivery' OR t.name='presence_status' AND n=1)`, viewer)
	require.NoError(t, err)
	session := cookie(viewer, viewerSub)
	var sample convRequestSample
	sync := func(query, extensions string) map[string]json.RawMessage {
		t.Helper()
		sample = convRequestSample{}
		started := time.Now()
		r := httptest.NewRequestWithContext(context.WithValue(t.Context(), convRequestSampleKey{}, &sample), http.MethodPost,
			"https://platform.test/_matrix/client/unstable/org.matrix.simplified_msc3575/sync"+query,
			strings.NewReader(`{"lists":{"all":{"ranges":[[0,99]],"timeline_limit":1}},"extensions":{`+extensions+`}}`))
		r.Header.Set("X-Alkemio-Client", "web")
		r.AddCookie(session)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		sample.elapsed, sample.bytes = time.Since(started), w.Body.Len()
		require.Equal(t, http.StatusOK, w.Code, w.Body)
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		return body
	}
	idle := func(extensions string) (convRequestSample, map[string]json.RawMessage, map[string]json.RawMessage) {
		t.Helper()
		first := sync("", extensions)
		samples := make([]convRequestSample, 0, 15)
		var next map[string]json.RawMessage
		for range cap(samples) {
			next = sync("?pos="+url.QueryEscape(convJSONString(t, first["pos"])), extensions)
			samples = append(samples, sample)
		}
		slices.SortFunc(samples, func(a, b convRequestSample) int { return cmp.Compare(a.elapsed, b.elapsed) })
		return samples[len(samples)/2], first, next
	}
	off, _, quiet := idle(``)
	require.NotContains(t, string(quiet["extensions"]), "presence")
	const enabled = `"org.continuwuity.presence_v2.msc4559.presence":{"enabled":true}`
	on, first, unchanged := idle(enabled)
	var updates map[string]struct {
		UserIDs map[string]json.RawMessage `json:"user_ids"`
	}
	require.NoError(t, json.Unmarshal(first["extensions"], &updates))
	sent := updates["org.continuwuity.presence_v2.msc4559.presence"].UserIDs
	require.Len(t, sent, peers+1, "the viewer and every peer")
	require.JSONEq(t, `{"presence":"online"}`, string(sent[matrixclient.MatrixIDs{Server: "platform.test"}.User(viewer)]))
	require.Equal(t, peers, strings.Count(string(first["extensions"]), `{"presence":"online","status":{"msg":"In a workshop"}}`))
	require.NotContains(t, string(unchanged["extensions"]), "presence")
	require.Zero(t, off.presenceReads)
	require.Equal(t, 1, on.presenceReads, "all peers are read together")
	require.Equal(t, off.sends+1, on.sends)
	sync("?timeout=1000&pos="+url.QueryEscape(convJSONString(t, unchanged["pos"])), enabled)
	require.Equal(t, 1, sample.presenceReads, "a long poll reads them for its response alone")
	t.Logf("sliding sync of %d peers, idle: extension off %d SQL sends, %d bytes, median %s; on %d SQL sends, %d bytes, median %s; first response carries %d bytes of extensions",
		peers, off.sends, off.bytes, off.elapsed, on.sends, on.bytes, on.elapsed, len(first["extensions"]))
}

func convPresencePeer(t *testing.T, pool *pgxpool.Pool, n int) uuid.UUID {
	t.Helper()
	peer, _ := convOtherActor(t, pool, fmt.Sprintf("presence-peer-%d", n), fmt.Sprintf("Presence peer %d", n))
	return peer
}

func testMatrixPresenceStatusFailures(t *testing.T, pool *pgxpool.Pool, faults *convStorageFaults,
	actor uuid.UUID, active convPresenceRequest, statusPath, setting string,
) {
	t.Helper()
	const offline = `{"presence":"offline","status_msg":"Do not publish"}`
	for _, control := range []struct {
		body, code string
		status     int
	}{
		{`{"presence":`, "M_BAD_JSON", http.StatusBadRequest},
		{`{"presence":"online","status_msg":7}`, "M_BAD_JSON", http.StatusBadRequest},
		{`{"presence":"busy"}`, "M_INVALID_PARAM", http.StatusBadRequest},
		{strings.Repeat("x", 1<<20+1), "M_TOO_LARGE", http.StatusRequestEntityTooLarge},
	} {
		result := active(http.MethodPut, statusPath, control.body, control.status)
		require.Equal(t, control.code, convJSONString(t, result["errcode"]))
	}
	active(http.MethodPut, setting, `{"show_online":"true"}`, http.StatusBadRequest)
	failWrite := func(query string) {
		faults.query.Store(&query)
		defer faults.query.Store(nil)
		result := active(http.MethodPut, statusPath, offline, http.StatusInternalServerError)
		require.Equal(t, "M_UNKNOWN", convJSONString(t, result["errcode"]), query)
	}
	for _, query := range []string{"NativeMatrixPreferenceBinding", "SetNativeMatrixPreference", "ReadMatrixPresenceDeliveries", "UpdateMatrixDelivery"} {
		failWrite(query)
	}
	missingKind := func(kindName string) {
		const rename = `UPDATE attribute_type SET name=$2 WHERE namespace='native' AND kind='actor_state' AND name=$1`
		hidden := kindName + "_unavailable"
		change, err := pool.Exec(t.Context(), rename, kindName, hidden)
		require.NoError(t, err)
		require.EqualValues(t, 1, change.RowsAffected())
		defer func() {
			_, err := pool.Exec(context.WithoutCancel(t.Context()), rename, hidden, kindName)
			require.NoError(t, err)
		}()
		result := active(http.MethodPut, statusPath, offline, http.StatusServiceUnavailable)
		require.Equal(t, "M_UNKNOWN", convJSONString(t, result["errcode"]), kindName)
	}
	missingKind("presence_status")
	missingKind("sync_delivery")
	device := convJSONString(t, active(http.MethodGet, "/v3/account/whoami", "", http.StatusOK)["device_id"])
	// A sync that saved its delivery meanwhile supersedes the presence write; a competing presence mode alone does not.
	competingUpdate := func() {
		changed, err := pool.Exec(t.Context(), `UPDATE entity_actor_attribute a
 SET value=jsonb_set(a.value,'{expires_at_unix}',to_jsonb(floor(extract(epoch FROM now()))::bigint+86400)),updated_at=now()
 FROM attribute_type k WHERE a.actor_id=$1 AND a.attribute_type_id=k.id AND k.namespace='native'
   AND k.name='sync_delivery' AND a.value->>'device'=$2`, actor, device)
		require.NoError(t, err)
		require.Positive(t, changed.RowsAffected())
	}
	faults.beforePresenceUpdate.Store(&competingUpdate)
	defer faults.beforePresenceUpdate.Store(nil)
	conflict := active(http.MethodPut, statusPath, offline, http.StatusConflict)
	require.Equal(t, "presence request superseded", convJSONString(t, conflict["error"]))
	var status string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT a.value->>'status_msg' FROM entity_actor_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.actor_id=$1 AND t.namespace='native' AND t.kind='actor_state' AND t.name='presence_status'`, actor).Scan(&status))
	require.Equal(t, "In a workshop", status, "every rejected write rolled back the attempted status change")
	// A successful offline status write removes this device's stored activity.
	active(http.MethodPut, statusPath, `{"presence":"offline","status_msg":"In a workshop"}`, http.StatusOK)
	var activity int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM entity_actor_attribute a
 JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.actor_id=$1 AND t.namespace='native' AND t.name='sync_delivery' AND a.value->>'device'=$2 AND a.value ? 'presence'`,
		actor, device).Scan(&activity))
	require.Zero(t, activity)
	active(http.MethodPut, statusPath, `{"presence":"online","status_msg":"In a workshop"}`, http.StatusOK)
}

func convConcurrentSendPair(t *testing.T, router http.Handler, pool *pgxpool.Pool, requests [2]*http.Request, faults *convStorageFaults) [2]uuid.UUID {
	t.Helper()
	witness := &convInsertWitness{arrived: make(chan struct{}, len(requests)), release: make(chan struct{}, 1)}
	sameKey := requests[0].URL.Path == requests[1].URL.Path
	if !sameKey {
		witness.finishFirst = make(chan struct{})
	}
	faults.inserts.Store(witness)
	defer faults.inserts.Store(nil)
	concurrent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan *httptest.ResponseRecorder, len(requests))
	for _, request := range requests {
		go func() {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request.WithContext(concurrent))
			finished <- response
		}()
	}
	for range requests {
		select {
		case <-witness.arrived:
		case <-concurrent.Done():
			t.Fatal("both requests must reach the insert concurrently")
		}
	}
	var waitingOn string
	if sameKey {
		// Both requests already checked the key. Let one commit before the other's insert.
		witness.release <- struct{}{}
	} else {
		close(witness.release)
		// The future timestamp gives both inserts the same candidate. Pause the first transaction
		// after its INSERT so the second reaches PostgreSQL before it commits.
		require.Eventually(t, func() bool {
			return pool.QueryRow(concurrent, `SELECT wait_event FROM pg_stat_activity
 WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '-- name: InsertNativeMessage %'
 AND wait_event IN ('advisory','transactionid') LIMIT 1`).Scan(&waitingOn) == nil
		}, 3*time.Second, 10*time.Millisecond)
		close(witness.finishFirst)
	}
	var ids [2]uuid.UUID
	for i := range ids {
		select {
		case response := <-finished:
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var result struct {
				Event string `json:"event_id"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			id, err := uuid.Parse(strings.TrimPrefix(result.Event, "$"))
			require.NoError(t, err)
			ids[i] = id
			if sameKey && i == 0 {
				close(witness.release)
			}
		case <-concurrent.Done():
			t.Fatal("concurrent sends did not finish")
		}
	}
	if sameKey {
		require.Equal(t, int32(1), witness.noInsert.Load(), "the duplicate must reach the database uniqueness check")
	} else {
		require.Zero(t, witness.noInsert.Load())
		if waitingOn == "transactionid" {
			require.Equal(t, int32(1), witness.timestampConflict.Load())
		}
		t.Logf("concurrent insert wait=%s timestamp conflicts=%d", waitingOn, witness.timestampConflict.Load())
	}
	return ids
}

type convStorageFaults struct {
	query                atomic.Pointer[string]
	inserts              atomic.Pointer[convInsertWitness]
	beforePresenceUpdate atomic.Pointer[func()]
}

type convInsertWitness struct {
	finishFirst                           chan struct{}
	firstInserted                         atomic.Bool
	arrived, release                      chan struct{}
	attempts, noInsert, timestampConflict atomic.Int32
}

type convInsertWitnessKey struct{}

func testMatrixBackwardHistoryStatements(t *testing.T, router http.Handler, request *http.Request, event uuid.UUID) {
	t.Helper()
	var sample convRequestSample
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request.WithContext(context.WithValue(request.Context(), convRequestSampleKey{}, &sample)))
	require.Equal(t, http.StatusOK, recorder.Code, "%s", recorder.Body)
	var page struct {
		Chunk []struct {
			EventID string `json:"event_id"`
		}
		End string `json:"end"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &page))
	require.Len(t, page.Chunk, 1)
	require.Contains(t, page.Chunk[0].EventID, event.String())
	require.NotEmpty(t, page.End)
	t.Logf("backward history: %d SQL sends, %d sync snapshot reads", sample.sends, sample.snapshotReads)
	require.Zero(t, sample.snapshotReads)
}

type convRequestSampleKey struct{}

type convRequestSample struct {
	elapsed                     time.Duration
	bytes, sends, presenceReads int
	deliveryWrites              int
	snapshotReads               int
}

func (f *convStorageFaults) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: UpdateMatrixDelivery ") {
		if update := f.beforePresenceUpdate.Swap(nil); update != nil {
			(*update)()
		}
	}
	if sample, ok := ctx.Value(convRequestSampleKey{}).(*convRequestSample); ok {
		sample.sends++
		switch {
		case strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationSnapshot "):
			sample.snapshotReads++
		case strings.HasPrefix(data.SQL, "-- name: NativeMatrixPeerPresence "):
			sample.presenceReads++
		case strings.HasPrefix(data.SQL, "-- name: UpdateMatrixDelivery "), strings.HasPrefix(data.SQL, "-- name: CreateMatrixDelivery "):
			sample.deliveryWrites++
		}
	}
	if query := f.query.Load(); query != nil &&
		(strings.HasPrefix(data.SQL, "-- name: "+*query+" ") || strings.HasPrefix(data.SQL, *query)) {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	if witness := f.inserts.Load(); witness != nil && strings.HasPrefix(data.SQL, "-- name: InsertNativeMessage ") {
		if witness.attempts.Add(1) <= 2 {
			witness.arrived <- struct{}{}
			select {
			case <-witness.release:
			case <-ctx.Done():
			}
		}
		return context.WithValue(ctx, convInsertWitnessKey{}, witness)
	}
	return ctx
}

func (*convStorageFaults) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	witness, ok := ctx.Value(convInsertWitnessKey{}).(*convInsertWitness)
	if !ok {
		return
	}
	// The SELECT over INSERT RETURNING only yields rows inserted by these non-VC sends.
	if data.Err == nil && data.CommandTag.Select() {
		if data.CommandTag.RowsAffected() == 0 {
			witness.noInsert.Add(1)
		} else if witness.finishFirst != nil && witness.firstInserted.CompareAndSwap(false, true) {
			select {
			case <-witness.finishFirst:
			case <-ctx.Done():
			}
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(data.Err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "message_scope_id_origin_server_ts_key" {
		witness.timestampConflict.Add(1)
	}
}

func convJSONString(t *testing.T, value json.RawMessage) string {
	t.Helper()
	var result string
	require.NoError(t, json.Unmarshal(value, &result))
	require.NotEmpty(t, result)
	return result
}

func convOtherActor(t *testing.T, pool *pgxpool.Pool, handle, name string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	external := uuid.New()
	var actor uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Other','User',$3,$4)->>'user_id')::uuid`, handle, handle+"@example.test", name, external).Scan(&actor)
	}))
	return actor, external
}

func convRoom(t *testing.T, pool *pgxpool.Pool, member, peer uuid.UUID, direct bool) uuid.UUID {
	t.Helper()
	var room uuid.UUID
	ctx := t.Context()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by)
			SELECT 'room', id, $1 FROM entity WHERE entity_type='messaging' AND parent_id=platform_id()
			RETURNING id`, member).Scan(&room); err != nil {
			return err
		}
		if direct {
			if _, err := tx.Exec(ctx, `INSERT INTO room(id,kind,pair_key) VALUES($1,'direct',conversation_pair($2,$3))`, room, member, peer); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,'group')`, room); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO profile(entity_id,entity_type,display_name) VALUES($1,'room','Cut 1 probe')`, room); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
			SELECT actor,$2,'member','user','room' FROM unnest($1::uuid[]) actor`, []uuid.UUID{member, peer}, room)
		return err
	}))
	return room
}

func convImportedText(t *testing.T, pool *pgxpool.Pool, room, actor uuid.UUID, at int64, body string) uuid.UUID {
	t.Helper()
	return convImportedEvent(t, pool, room, actor, at, "text", &body)
}

func convImportedEvent(t *testing.T, pool *pgxpool.Pool, room, actor uuid.UUID, at int64, eventKind string, body *string) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var id uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		id, err = convInsertImportedEvent(ctx, tx, room, actor, at, eventKind, body)
		return err
	}))
	return id
}

func convInsertImportedEvent(ctx context.Context, tx pgx.Tx, room, actor uuid.UUID, at int64, eventKind string, body *string) (uuid.UUID, error) {
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
		SELECT $1,$2,t.id,$3,
		       jsonb_strip_nulls(jsonb_build_object('body',$4::text,'refs',jsonb_build_object('actors',jsonb_build_array($3::uuid),'subjects','[]'::jsonb)))
		FROM attribute_type t WHERE t.namespace='native' AND t.name=$5 RETURNING id`, room, at, actor, body, eventKind).Scan(&id)
	return id, err
}

func testMatrixDirectMedia(t *testing.T, pool *pgxpool.Pool, room, member, peer uuid.UUID, memberCookie *http.Cookie,
	request func(*testing.T, string, string, string, *http.Cookie, int) map[string]json.RawMessage,
) {
	ctx := t.Context()
	mediaRoom := convRoom(t, pool, member, peer, false)
	path := "/v3/rooms/" + url.PathEscape("!"+mediaRoom.String()+":platform.test") + "/messages?dir=b"
	event, file, locator := convImportedMedia(t, pool, mediaRoom, member)
	var foreignLocator uuid.UUID
	checkMedia := func(available bool) {
		t.Helper()
		for _, probe := range []struct{ path, field string }{
			{"/v3/sync", "rooms"}, {path, "chunk"},
		} {
			result := request(t, "GET", probe.path, "", memberCookie, http.StatusOK)
			body := string(result[probe.field])
			require.Contains(t, body, "$"+event.String())
			require.Contains(t, body, `"msgtype":"m.image"`)
			require.Contains(t, body, `"body":"image.png"`)
			require.NotContains(t, body, file.String())
			require.NotContains(t, body, "mxc://platform.test/"+foreignLocator.String())
			mxc := "mxc://platform.test/" + locator.String()
			if available {
				require.Contains(t, body, mxc)
			} else {
				require.NotContains(t, body, mxc)
			}
		}
	}
	checkMedia(false)
	_, err := pool.Exec(ctx, `UPDATE message SET media_file_id=$2 WHERE id=$1`, event, file)
	var violation *pgconn.PgError
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "23514", violation.Code, "the two message media fields must be set together")

	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO link(owner_entity_id,role,uri,file_id)
			VALUES($1,link_protocol_role('mxc'),'mxc://legacy.test/other-room-image',$2) RETURNING id`, room, file).Scan(&foreignLocator); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE message SET media_file_id=$2, media_locator_id=$3 WHERE id=$1`, event, file, foreignLocator)
		return err
	}))
	checkMedia(false)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, mediaRoom, file); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE message SET media_locator_id=$2 WHERE id=$1`, event, locator)
		return err
	}))
	checkMedia(true)
	_, err = pool.Exec(ctx, `DELETE FROM link WHERE id=$1`, locator)
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "message_media_locator_id_fkey", violation.ConstraintName)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE message SET media_file_id=NULL,media_locator_id=NULL WHERE id=$1`, event); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM link WHERE file_id=$1`, file); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM file WHERE id=$1`, file)
		return err
	}))
	checkMedia(false)
}

func convImportedMedia(t *testing.T, pool *pgxpool.Pool, room, actor uuid.UUID) (event, file, locator uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		event, err = convInsertImportedEvent(ctx, tx, room, actor, 1000, "media", nil)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `WITH b AS (
			INSERT INTO blob(content_hash,name,size,committed)
			VALUES(sha256('matrix-test-image'::bytea),'matrix-test-image',7,true) RETURNING content_hash
		), f AS (
			INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
			SELECT entity_bucket(platform_id()),content_hash,'image/png',7,'image.png',
			       '{"format":"image/png","format_version":1}',$2,'attached' FROM b RETURNING id
		)
		INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
		SELECT $1,link_protocol_role('mxc'),'mxc://legacy.test/image',f.id,$2 FROM f RETURNING file_id,id`,
			room, actor).Scan(&file, &locator)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE message SET payload=payload ||
			jsonb_build_object('body','image.png','file_id',$2::uuid,'locator_id',$3::uuid,'media_type','image') WHERE id=$1`,
			event, file, locator)
		return err
	}))
	return event, file, locator
}

type convMetadata struct {
	Viewer struct {
		Matrix *app.MatrixAccess
	}
	Config struct {
		Matrix app.ConfigMatrix
	}
}

func convMatrixMetadata(t *testing.T, router http.Handler, cookie *http.Cookie) convMetadata {
	t.Helper()
	const body = `{"query":"{viewer{id matrix{userId sessionBaseUrl expiresAt}} config{matrix{homeserverUrl serverName sessionBaseUrl}}}"}`
	request := httptest.NewRequest(http.MethodPost, "/api/private/graphql", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var parsed struct {
		Data   convMetadata
		Errors json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &parsed))
	require.Empty(t, parsed.Errors, response.Body.String())
	return parsed.Data
}

type convMatrixRequest func(*testing.T, string, string, string, *http.Cookie, int) map[string]json.RawMessage

func testMatrixProjectedRoomWrites(t *testing.T, pool *pgxpool.Pool, space, member uuid.UUID, roomID string,
	memberCookie, outsiderCookie *http.Cookie, request convMatrixRequest, router http.Handler,
) {
	t.Helper()
	ctx := t.Context()
	t.Run("projected room writes use current room privileges", func(t *testing.T) {
		var post, comments, updates uuid.UUID
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin'),($1,$2,'member') ON CONFLICT DO NOTHING`, member, space); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
  VALUES(create_entity_with_profile('post',$1,NULL,'Projected comments',p_created_by=>$2),'text') RETURNING id`, space, member).Scan(&post); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO room(id,kind)
  VALUES(create_entity_with_profile('room',$1,NULL,'Projected comments',p_created_by=>$2),'comments') RETURNING id`, post, member).Scan(&comments); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
  VALUES(create_entity_with_profile('room',$1,NULL,'Projected updates',p_created_by=>$2),'updates') RETURNING id`, space, member).Scan(&updates)
		}))
		wire := func(id uuid.UUID) string { return "!" + id.String() + ":platform.test" }
		path := func(id uuid.UUID) string { return "/v3/rooms/" + url.PathEscape(wire(id)) }
		previous := convImportedText(t, pool, comments, member, 1000, "comment before opening the post")
		const document = `query($post:UUID!){ node(id:$post){ ... on Post { room{id kind messageCount} } } post(id:$post){room{id}} }`
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"post": post}})
		require.NoError(t, err)
		graph := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		graph.Header.Set("Content-Type", "application/json")
		graph.AddCookie(memberCookie)
		answer := httptest.NewRecorder()
		router.ServeHTTP(answer, graph)
		require.Equal(t, http.StatusOK, answer.Code, answer.Body.String())
		var data struct {
			Data struct {
				Node struct {
					Room struct {
						ID   uuid.UUID
						Kind string
					}
				}
				Post struct{ Room struct{ ID uuid.UUID } }
			}
			Errors json.RawMessage
		}
		require.NoError(t, json.Unmarshal(answer.Body.Bytes(), &data))
		require.Empty(t, data.Errors, answer.Body.String())
		require.Equal(t, comments, data.Data.Node.Room.ID)
		require.Equal(t, "COMMENTS", data.Data.Node.Room.Kind)
		require.Equal(t, data.Data.Node.Room.ID, data.Data.Post.Room.ID)
		comments = data.Data.Node.Room.ID // the same UUID drives native Matrix calls below

		conversations := request(t, "GET", "/v3/sync", "", memberCookie, http.StatusOK)
		require.Contains(t, string(conversations["rooms"]), roomID)
		require.NotContains(t, string(conversations["rooms"]), wire(comments))
		require.NotContains(t, string(conversations["rooms"]), wire(updates))
		selection := url.Values{"io.alkemio.rooms": {wire(comments), wire(updates)},
			"since": {convJSONString(t, conversations["next_batch"])}}
		initial := request(t, "GET", "/v3/sync?"+selection.Encode(), "", memberCookie, http.StatusOK)
		require.Contains(t, string(initial["rooms"]), roomID)
		require.Contains(t, string(initial["rooms"]), wire(comments))
		require.Contains(t, string(initial["rooms"]), wire(updates))
		require.Contains(t, string(initial["rooms"]), matrixclient.Event(previous))
		const message = `{"msgtype":"m.text","body":"content-room message"}`
		send := func(room uuid.UUID, txn, body string, cookie *http.Cookie, status int) map[string]json.RawMessage {
			return request(t, "PUT", path(room)+"/send/m.room.message/"+txn, body, cookie, status)
		}
		update := convJSONString(t, send(updates, "owner-update", message, memberCookie, http.StatusOK)["event_id"])
		send(updates, "reader-update", message, outsiderCookie, http.StatusForbidden)
		readerSelection := url.Values{"io.alkemio.rooms": {wire(updates)}}
		readerDefault := request(t, http.MethodGet, "/v3/sync", "", outsiderCookie, http.StatusOK)
		require.NotContains(t, string(readerDefault["rooms"]), wire(updates))
		readerUpdates := request(t, http.MethodGet, "/v3/sync?"+readerSelection.Encode(), "", outsiderCookie, http.StatusOK)
		require.Contains(t, string(readerUpdates["rooms"]), update)
		comment := convJSONString(t, send(comments, "comment", message, memberCookie, http.StatusOK)["event_id"])
		t.Run("a comment of 5000 UTF-16 units is stored", func(t *testing.T) {
			long := strings.Repeat("😀", 2500)
			body := fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, long)
			event := convJSONString(t, send(comments, "long-comment", body, memberCookie, http.StatusOK)["event_id"])
			edit := fmt.Sprintf(`{"msgtype":"m.text","body":"* edit","m.new_content":{"msgtype":"m.text","body":%q},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, long+"!", event)
			send(comments, "long-comment-edit", edit, memberCookie, http.StatusOK)
			var stored int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND payload->>'body' IN ($2,$3)`,
				comments, long, long+"!").Scan(&stored))
			require.Equal(t, 2, stored, "the comment and its edit are both stored")
		})
		reply := fmt.Sprintf(`{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":%q}}}`, comment)
		replyID := convJSONString(t, send(comments, "reply", reply, memberCookie, http.StatusOK)["event_id"])
		reaction := fmt.Sprintf(`{"m.relates_to":{"event_id":%q,"rel_type":"m.annotation","key":"+1"}}`, comment)
		request(t, "PUT", path(comments)+"/send/m.reaction/reaction", reaction, memberCookie, http.StatusOK)
		marker := fmt.Sprintf(`{"m.fully_read":%q,"m.read.private":%q}`, replyID, replyID)
		request(t, "POST", path(comments)+"/read_markers", marker, memberCookie, http.StatusOK)
		selection.Set("since", convJSONString(t, initial["next_batch"]))
		incremental := request(t, "GET", "/v3/sync?"+selection.Encode(), "", memberCookie, http.StatusOK)
		for _, value := range []string{update, comment, replyID, `"type":"m.fully_read"`, `"m.read.private"`} {
			require.Contains(t, string(incremental["rooms"]), value)
		}
		require.Contains(t, string(request(t, "GET", path(comments)+"/messages?dir=b", "", memberCookie, http.StatusOK)["chunk"]), replyID)
		_, err = pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',false,NULL,NULL)::authz_scalar
  WHERE entity_id=$1 AND fact_id='comments_enabled'`, post)
		require.NoError(t, err)
		edit := fmt.Sprintf(`{"msgtype":"m.text","body":"* edit","m.new_content":{"msgtype":"m.text","body":"edit"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, comment)
		send(comments, "closed-comment", message, memberCookie, http.StatusForbidden)
		send(comments, "closed-edit", edit, memberCookie, http.StatusForbidden)
	})
}

// Every session syncs the reader's chats plus the rooms it names; Element names none.
func testMatrixSyncRoomSet(t *testing.T, pool *pgxpool.Pool, router http.Handler, space uuid.UUID, roomID string,
	memberCookie *http.Cookie, request convMatrixRequest,
) {
	t.Helper()
	ctx := t.Context()
	t.Run("every Matrix session syncs its chats plus the rooms it names", func(t *testing.T) {
		var updates uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT r.id FROM room r JOIN entity e ON e.id=r.id
 WHERE e.parent_id=$1 AND r.kind='updates'`, space).Scan(&updates))
		updateID, spaceID := "!"+updates.String()+":platform.test", "!"+space.String()+":platform.test"
		bearer := func(method, path, body string, status int) string {
			t.Helper()
			r := httptest.NewRequestWithContext(ctx, method, "https://platform.test/_matrix/client"+path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer hosted-token")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			require.Equal(t, status, w.Code, "%s", w.Body)
			return w.Body.String()
		}
		const sliding, list = "/unstable/org.matrix.simplified_msc3575/sync", `"lists":{"all":{"ranges":[[0,99]]}}`
		for _, body := range []string{
			bearer(http.MethodGet, "/v3/sync", "", http.StatusOK),
			bearer(http.MethodGet, "/v3/joined_rooms", "", http.StatusOK),
			bearer(http.MethodPost, sliding, `{`+list+`}`, http.StatusOK),
		} {
			require.Contains(t, body, roomID)
			require.NotContains(t, body, spaceID, "a client naming no room gets no space")
			require.NotContains(t, body, updateID, "a client naming no room gets no content room")
		}
		named := url.Values{"io.alkemio.rooms": {updateID}}
		require.Contains(t, bearer(http.MethodGet, "/v3/sync?"+named.Encode(), "", http.StatusOK), updateID)
		require.Contains(t, bearer(http.MethodPost, sliding, fmt.Sprintf(`{%s,"io.alkemio.rooms":[%q]}`, list, updateID), http.StatusOK), updateID)
		subscribed := bearer(http.MethodPost, sliding, fmt.Sprintf(`{"conn_id":"held",%s,"room_subscriptions":{%q:{}}}`, list, updateID), http.StatusOK)
		require.Contains(t, subscribed, updateID)
		var held struct {
			Pos string `json:"pos"`
		}
		require.NoError(t, json.Unmarshal([]byte(subscribed), &held))
		dropped := bearer(http.MethodPost, sliding+"?pos="+url.QueryEscape(held.Pos), `{"conn_id":"held",`+list+`}`, http.StatusOK)
		require.NotContains(t, dropped, updateID, "dropping a subscription neither lists the room nor reports a leave")
		require.Contains(t, bearer(http.MethodGet, "/v3/sync?io.alkemio.rooms=not-a-room", "", http.StatusBadRequest), "M_INVALID_PARAM")
		require.Contains(t, bearer(http.MethodPost, sliding, `{"io.alkemio.rooms":["not-a-room"]}`, http.StatusBadRequest), "M_INVALID_PARAM")

		require.NotContains(t, string(request(t, http.MethodGet, "/v3/sync", "", memberCookie, http.StatusOK)["rooms"]), updateID)
		web := request(t, http.MethodGet, "/v3/sync?"+named.Encode(), "", memberCookie, http.StatusOK)
		require.Contains(t, string(web["rooms"]), updateID)
	})
}

func testMatrixForumScope(t *testing.T, pool *pgxpool.Pool, memberCookie *http.Cookie, request convMatrixRequest) {
	t.Helper()
	ctx := t.Context()
	t.Run("hierarchy discovers rooms the platform client can request", func(t *testing.T) {
		var forum uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum'`).Scan(&forum))
		forumID := "!" + forum.String() + ":platform.test"
		path := "/v1/rooms/" + url.PathEscape(forumID) + "/hierarchy?max_depth=1"
		page := request(t, "GET", path, "", memberCookie, http.StatusOK)
		var nodes []struct {
			ID       string            `json:"room_id"`
			Kind     string            `json:"room_type"`
			Children []json.RawMessage `json:"children_state"`
		}
		require.NoError(t, json.Unmarshal(page["rooms"], &nodes))
		require.Len(t, nodes, 9)
		require.Equal(t, forumID, nodes[0].ID)
		require.Len(t, nodes[0].Children, 8)
		selection := url.Values{}
		for _, node := range nodes {
			require.Equal(t, "m.space", node.Kind)
			selection.Add("io.alkemio.rooms", node.ID)
		}
		named, err := json.Marshal(selection["io.alkemio.rooms"])
		require.NoError(t, err)
		classic := request(t, "GET", "/v3/sync?"+selection.Encode(), "", memberCookie, http.StatusOK)
		var rooms struct {
			Join map[string]json.RawMessage `json:"join"`
		}
		require.NoError(t, json.Unmarshal(classic["rooms"], &rooms))
		require.Contains(t, string(rooms.Join[forumID]), `"type":"m.space.child"`)
		for _, node := range nodes {
			require.Contains(t, rooms.Join, node.ID)
		}
		body := fmt.Sprintf(`{"io.alkemio.rooms":%s,"room_subscriptions":{%q:{"required_state":[["m.room.create",""],["m.space.child","*"]]}}}`,
			named, forumID)
		const slidingPath = "/unstable/org.matrix.simplified_msc3575/sync"
		sliding := request(t, "POST", slidingPath, body, memberCookie, http.StatusOK)
		var window map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(sliding["rooms"], &window))
		require.Len(t, window, 1)
		require.Contains(t, string(window[forumID]), `"type":"m.space.child"`)
		pos := convJSONString(t, sliding["pos"])
		require.NotEmpty(t, pos)
		// The forum is read on every poll, being outside the kept conversations: unchanged, it is not sent again, or every
		// long poll of a client subscribed to it would answer at once.
		again := request(t, "POST", slidingPath+"?timeout=1000&pos="+url.QueryEscape(pos), body, memberCookie, http.StatusOK)
		var idle map[string]json.RawMessage
		if raw := again["rooms"]; len(raw) != 0 {
			require.NoError(t, json.Unmarshal(raw, &idle))
		}
		require.Empty(t, idle, "an unchanged subscribed forum is not sent again, so the long poll waits for its timeout")
	})
}

func testMatrixHostedBearer(t *testing.T, pool *pgxpool.Pool, router http.Handler, bearer convHostedBearer, room uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	t.Run("hosted Matrix discovers the homeserver and syncs with its durable bearer grant", func(t *testing.T) {
		p := bearer.principal
		for _, principal := range []app.MatrixPrincipal{p, bearer.outsider} {
			_, err := pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT $1,$1,id,$2,jsonb_build_object('requester',$1::uuid,'provider_subject',$3::uuid,
 'consent_request_id',$4::uuid,'client_id',$5::text,'state','live','bound_at',now())
 FROM attribute_type WHERE namespace='core' AND name='matrix_device'`,
				principal.EffectiveID, principal.DeviceID, principal.Subject, principal.ConsentRequestID, principal.ClientID)
			require.NoError(t, err)
		}
		var sample convRequestSample
		request := func(method, path, authorization, body string, status int) *httptest.ResponseRecorder {
			t.Helper()
			sample = convRequestSample{}
			started := time.Now()
			r := httptest.NewRequestWithContext(context.WithValue(ctx, convRequestSampleKey{}, &sample), method, path, strings.NewReader(body))
			r.Header.Set("Origin", "https://app.element.io")
			if body != "" {
				r.Header.Set("Content-Type", "application/json")
			}
			if authorization != "" {
				r.Header.Set("Authorization", authorization)
			}
			if method == http.MethodOptions {
				r.Header.Set("Access-Control-Request-Method", "GET")
				r.Header.Set("Access-Control-Request-Headers", "Authorization")
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			sample.elapsed, sample.bytes = time.Since(started), w.Body.Len()
			require.Equal(t, status, w.Code, "%s %s: %s", method, path, w.Body)
			require.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
			return w
		}
		discovery := request("GET", "/.well-known/matrix/client", "", "", http.StatusOK)
		require.JSONEq(t, `{"m.homeserver":{"base_url":"https://platform.test"},"io.element.e2ee":{"default":false}}`, discovery.Body.String())
		request("GET", "/_matrix/client/versions", "", "", http.StatusOK)
		request("OPTIONS", "/_matrix/client/v3/sync", "", "", http.StatusOK)
		request("GET", "/_matrix/client/v3/account/whoami", "", "", http.StatusUnauthorized)
		const token = "Bearer hosted-token"
		request(http.MethodGet, "/_matrix/client/v3/account/3pid", "", "", http.StatusUnauthorized)
		thirdParty := request(http.MethodGet, "/_matrix/client/v3/account/3pid", token, "", http.StatusOK)
		require.JSONEq(t, `{"threepids":[]}`, thirdParty.Body.String())
		for _, authorization := range []string{"", token} {
			refusal := request(http.MethodPost, "/_matrix/client/v3/register", authorization, "{}", http.StatusForbidden)
			require.Contains(t, refusal.Body.String(), "M_FORBIDDEN")
		}
		who := request("GET", "/_matrix/client/v3/account/whoami", token, "", http.StatusOK)
		require.Contains(t, who.Body.String(), p.DeviceID)
		protocols := request(http.MethodGet, "/_matrix/client/v3/thirdparty/protocols", token, "", http.StatusOK)
		require.JSONEq(t, `{}`, protocols.Body.String())
		user := "@" + p.EffectiveID.String() + ":platform.test"
		profilePath := "/_matrix/client/v3/profile/" + url.PathEscape(user)
		request("GET", profilePath, "", "", http.StatusUnauthorized)
		profile := request("GET", profilePath, token, "", http.StatusOK)
		require.JSONEq(t, `{"displayname":"Runtime host"}`, profile.Body.String())
		missingProfile := "/_matrix/client/v3/profile/" + url.PathEscape("@"+uuid.NewString()+":platform.test")
		request("GET", missingProfile, token, "", http.StatusNotFound)
		deviceKey := fmt.Sprintf(`{"user_id":%q,"device_id":%q,"algorithms":["m.megolm.v1.aes-sha2"],"keys":{"ed25519:fixture":"public"},"signatures":{%q:{"ed25519:fixture":"signature"}}}`,
			user, p.DeviceID, user)
		upload := request("POST", "/_matrix/client/v3/keys/upload", token, `{"device_keys":`+deviceKey+`}`, http.StatusOK)
		require.JSONEq(t, `{"one_time_key_counts":{}}`, upload.Body.String())
		query := request("POST", "/_matrix/client/v3/keys/query", token, fmt.Sprintf(`{"device_keys":{%q:[]}}`, user), http.StatusOK)
		require.JSONEq(t, fmt.Sprintf(`{"device_keys":{%q:{%q:%s}},"failures":{},"master_keys":{},"self_signing_keys":{},"user_signing_keys":{}}`, user, p.DeviceID, deviceKey), query.Body.String())
		const publicRooms = 768
		authorID, _ := convOtherActor(t, pool, "matrix-public-room-author", "Public room author")
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `CREATE TEMP TABLE matrix_test_posts(id uuid) ON COMMIT DROP`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `WITH category AS (SELECT id FROM entity WHERE entity_type='forum_category' LIMIT 1),
 posts AS (INSERT INTO post(id,content_kind)
  SELECT create_entity_with_profile('post',category.id,NULL,'Projected post ' || n,p_created_by=>$1),'text'
  FROM category CROSS JOIN generate_series(1,$2::int) n RETURNING id)
 INSERT INTO matrix_test_posts SELECT id FROM posts`, authorID, publicRooms); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'public')::authz_scalar
 WHERE fact_id='discussion_privacy' AND entity_id IN (SELECT id FROM matrix_test_posts)`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO room(id,kind)
 SELECT create_entity_with_profile('room',id,NULL,'Projected room',p_created_by=>$1),'comments' FROM matrix_test_posts`, authorID)
			return err
		}))
		sync := request("GET", "/_matrix/client/v3/sync", token, "", http.StatusOK)
		assertHostedConversationState(t, sync.Body.Bytes(), "!"+room.String()+":platform.test", user)
		var deliveryCount, deliveryBytes, deliveredRooms int
		var deliveryWrittenAt time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*),max(octet_length(a.value::text)),max(jsonb_array_length(a.value->'rooms')),max(a.updated_at)
 FROM entity_actor_attribute a JOIN attribute_type k ON k.id=a.attribute_type_id
 WHERE a.actor_id=$1 AND k.namespace='native' AND k.name='sync_delivery' AND a.value->>'device'=$2`,
			p.EffectiveID, p.DeviceID).Scan(&deliveryCount, &deliveryBytes, &deliveredRooms, &deliveryWrittenAt))
		require.Equal(t, 1, deliveryCount)
		require.Less(t, deliveredRooms, publicRooms, "Element syncs its chats, not the public content rooms")
		var initial map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(sync.Body.Bytes(), &initial))
		next := request("GET", "/_matrix/client/v3/sync?since="+url.QueryEscape(convJSONString(t, initial["next_batch"])), token, "", http.StatusOK)
		t.Logf("Classic idle continued sync: %d bytes across %d delivered rooms", next.Body.Len(), deliveredRooms)
		var continued map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(next.Body.Bytes(), &continued))
		require.JSONEq(t, `{"join":{},"leave":{},"invite":{}}`, string(continued["rooms"]))
		steady := request("GET", "/_matrix/client/v3/sync?since="+url.QueryEscape(convJSONString(t, continued["next_batch"])), token, "", http.StatusOK)
		var steadyBody map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(steady.Body.Bytes(), &steadyBody))
		require.JSONEq(t, `{"events":[]}`, string(steadyBody["presence"]))
		require.Equal(t, 1, sample.presenceReads, "one batch even for the large room set")
		require.Zero(t, sample.deliveryWrites)
		t.Logf("presence idle stock sync: %d bytes, %d SQL sends (%d peer presence reads), %s across %d rooms and a %d-byte delivery", sample.bytes, sample.sends, sample.presenceReads, sample.elapsed, deliveredRooms, deliveryBytes)
		var resumedWrittenAt time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT a.updated_at
 FROM entity_actor_attribute a JOIN attribute_type k ON k.id=a.attribute_type_id
 WHERE a.actor_id=$1 AND k.namespace='native' AND k.name='sync_delivery' AND a.value->>'device'=$2`,
			p.EffectiveID, p.DeviceID).Scan(&resumedWrittenAt))
		require.Equal(t, deliveryWrittenAt, resumedWrittenAt, "unchanged sync skips the delivery write")
		request("GET", "/_matrix/client/v3/sync?set_presence=offline", token, "", http.StatusOK)
		var quietDeliveries int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.actor_id=$1 AND t.namespace='native' AND t.name='sync_delivery' AND a.value->>'device'=$2
   AND NOT (a.value ? 'presence' OR a.value ? 'expires_at_unix')`, p.EffectiveID, p.DeviceID).Scan(&quietDeliveries))
		require.Equal(t, 1, quietDeliveries, "an offline stock connection omits both connection activity and browser expiry")
		var forum uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum'`).Scan(&forum))
		require.NotContains(t, sync.Body.String(), "!"+forum.String()+":platform.test", "Element's default sync holds no space or content room")
		var public uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT r.id FROM room r JOIN profile p ON p.entity_id=r.id
 WHERE p.display_name='Projected room' LIMIT 1`).Scan(&public))
		publicID := "!" + public.String() + ":platform.test"
		require.NotContains(t, sync.Body.String(), publicID)
		require.Contains(t, request("GET", "/_matrix/client/v3/sync?"+url.Values{"io.alkemio.rooms": {publicID}}.Encode(), token, "", http.StatusOK).Body.String(),
			publicID, "a named public content room is served")

		organization := createRoomOrganization(t, pool, p.RequesterID)
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`, p.RequesterID, organization)
		require.NoError(t, err)
		setCreateRoomContact(t, pool, p.RequesterID, "any_registered")
		group := fmt.Sprintf(`{"onBehalfOf":%q,"invite":[%q]}`, organization, user)
		created := request(http.MethodPost, "/_matrix/client/v3/createRoom", token, group, http.StatusOK)
		var result map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(created.Body.Bytes(), &result))
		roomID, err := (matrixclient.MatrixIDs{Server: "platform.test"}).ParseRoom(convJSONString(t, result["room_id"]))
		require.NoError(t, err)
		var author uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT created_by FROM entity WHERE id=$1`, roomID).Scan(&author))
		require.Equal(t, organization, author)
		stillSelf := request(http.MethodGet, "/_matrix/client/v3/account/whoami", token, "", http.StatusOK)
		require.JSONEq(t, who.Body.String(), stillSelf.Body.String())
	})
}

func assertHostedConversationState(t *testing.T, body []byte, room, user string) {
	t.Helper()
	var sync struct {
		Rooms struct {
			Join map[string]struct {
				State struct {
					Events []struct {
						Type     string          `json:"type"`
						StateKey string          `json:"state_key"`
						Content  json.RawMessage `json:"content"`
					} `json:"events"`
				} `json:"state"`
			} `json:"join"`
		} `json:"rooms"`
	}
	require.NoError(t, json.Unmarshal(body, &sync))
	require.Contains(t, sync.Rooms.Join, room)
	state := make(map[[2]string]json.RawMessage)
	for _, event := range sync.Rooms.Join[room].State.Events {
		state[[2]string{event.Type, event.StateKey}] = event.Content
	}
	require.JSONEq(t, `{"m.federate":false,"room_version":"11"}`, string(state[[2]string{"m.room.create", ""}]))
	require.JSONEq(t, `{"membership":"join","displayname":"Runtime host"}`, string(state[[2]string{"m.room.member", user}]))
}

type convHostedBearer struct{ principal, outsider app.MatrixPrincipal }

func (b convHostedBearer) Authenticate(_ context.Context, token string) (*app.MatrixPrincipal, error) {
	switch token {
	case "hosted-token":
		return &b.principal, nil
	case "outsider-token":
		return &b.outsider, nil
	default:
		return nil, app.ErrUnauthenticated
	}
}

// Calendar pages use the same room UUID as the event detail and native Matrix.
func testCalendarEventCommentRoom(t *testing.T, pool *pgxpool.Pool, space, member uuid.UUID, cookie *http.Cookie,
	request convMatrixRequest, router http.Handler,
) {
	t.Helper()
	ctx := t.Context()
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`, member, space)
	require.NoError(t, err)
	postControlsStage(t, &documentFixture{pool: pool, space: space, admin: member})
	graph := func(doc string, variables map[string]any, caller *http.Cookie, data any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": doc, "variables": variables})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if caller != nil {
			req.AddCookie(caller)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		payload := struct {
			Data   any
			Errors []json.RawMessage
		}{Data: data}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
		require.Empty(t, payload.Errors, response.Body.String())
	}
	create := func(title, day string) uuid.UUID {
		t.Helper()
		var data struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		blueprint := postControlsBlueprint("event", title, map[string]any{"starts_on": day}, nil)
		graph(postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": space, "blueprint": blueprint}}, cookie, &data)
		require.NotEqual(t, uuid.Nil, data.CreatePost.Node.ID)
		return data.CreatePost.Node.ID
	}
	event, next := create("Calendar with comments", "2030-01-01"), create("Calendar continuation", "2030-01-02")
	var room uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT r.id FROM room r JOIN entity e ON e.id=r.id WHERE e.parent_id=$1 AND r.kind='comments'`, event).Scan(&room))
	type roomFace struct {
		ID   uuid.UUID
		Kind string
	}
	type postFace struct {
		ID   uuid.UUID
		Room *roomFace
	}
	type eventPage struct {
		Edges []struct {
			Node   postFace
			Cursor string
		}
		PageInfo struct {
			HasNextPage, HasPreviousPage bool
			EndCursor                    string
		}
	}
	const detailDoc = `query($id:UUID!){node(id:$id){id ... on Post{...EventFields}} post(id:$id){id ...EventFields}}
 fragment EventFields on Post{content{... on EventContent{startsOn startsAt allDay}} room{id kind}}`
	var detail struct{ Node, Post postFace }
	graph(detailDoc, map[string]any{"id": event}, cookie, &detail)
	require.Equal(t, postFace{ID: event, Room: &roomFace{ID: room, Kind: "COMMENTS"}}, detail.Node)
	require.Equal(t, detail.Node, detail.Post)
	page := func(selection string, after *string, caller *http.Cookie) eventPage {
		t.Helper()
		var data struct{ SpaceEvents eventPage }
		graph(`query($space:UUID!,$after:String){spaceEvents(space:$space,first:1,after:$after){
 edges{cursor node{id about{displayName} content{... on EventContent{startsOn startsAt allDay}} `+selection+`}} pageInfo{hasNextPage hasPreviousPage endCursor}}}`,
			map[string]any{"space": space, "after": after}, caller, &data)
		require.Len(t, data.SpaceEvents.Edges, 1)
		return data.SpaceEvents
	}
	compare := func(after *string, id uuid.UUID) eventPage {
		t.Helper()
		unselected := page("", after, cookie)
		selected := page("room{id kind}", after, cookie)
		require.Equal(t, id, selected.Edges[0].Node.ID)
		require.NotNil(t, selected.Edges[0].Node.Room)
		if id == event {
			require.Equal(t, detail.Node.Room, selected.Edges[0].Node.Room)
		}
		selected.Edges[0].Node.Room = nil
		require.Equal(t, unselected, selected)
		return selected
	}
	first := compare(nil, event)
	require.True(t, first.PageInfo.HasNextPage)
	second := compare(&first.PageInfo.EndCursor, next)
	require.True(t, second.PageInfo.HasPreviousPage)
	require.False(t, second.PageInfo.HasNextPage)

	history := convImportedText(t, pool, room, member, 2000, "calendar event comment")
	wire := "!" + detail.Node.Room.ID.String() + ":platform.test"
	selection := url.Values{"io.alkemio.rooms": {wire}}
	sync := request(t, http.MethodGet, "/v3/sync?"+selection.Encode(), "", cookie, http.StatusOK)
	require.Contains(t, string(sync["rooms"]), wire)
	require.Contains(t, string(sync["rooms"]), matrixclient.Event(history))
	messages := request(t, http.MethodGet, "/v3/rooms/"+url.PathEscape(wire)+"/messages?dir=b", "", cookie, http.StatusOK)
	require.Contains(t, string(messages["chunk"]), matrixclient.Event(history))

	// Give the visitor READ on the space and event, with no cascade to the room.
	_, err = pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id) FROM grant_rule)+o,targets.id,c.id,'READ',false
 FROM unnest($1::uuid[]) WITH ORDINALITY targets(id,o)
 CROSS JOIN LATERAL (SELECT id FROM criterion WHERE subject_match='audience' AND audience='anonymous' ORDER BY id LIMIT 1) c`,
		[]uuid.UUID{space, event})
	require.NoError(t, err)
	graph(detailDoc, map[string]any{"id": event}, nil, &detail)
	require.Equal(t, postFace{ID: event}, detail.Node)
	require.Equal(t, detail.Node, detail.Post)
	require.Equal(t, detail.Node, page("room{id kind}", nil, nil).Edges[0].Node)
}

// testChatFoldersPreference covers the chat folders account data: a stored value reads back as written, any shape the schema
// refuses is a 400, and only the owner reaches the path.
func testChatFoldersPreference(t *testing.T, path string, request func(*testing.T, string, string, string, *http.Cookie, int) map[string]json.RawMessage, owner, other *http.Cookie) {
	t.Helper()
	const folders = `{"version":1,"folders":[{"id":"all","kind":"all","position":0,"is_hidden":false,"shows_unread_count":true},` +
		`{"id":"fld_1-A","kind":"custom","title":"Clients","icon":"💼","position":1,"is_hidden":false,"shows_unread_count":true,` +
		`"rules":{"include_people":false,"include_groups":true,"unread_only":false,"exclude_muted":true}}],"deleted_ids":["fld_0"]}`
	request(t, "PUT", path+"io.alkemio.chat_folders", folders, owner, http.StatusOK)
	stored, err := json.Marshal(request(t, "GET", path+"io.alkemio.chat_folders", "", owner, http.StatusOK))
	require.NoError(t, err)
	require.JSONEq(t, folders, string(stored))
	for _, invalid := range []string{
		`{"version":1,"folders":[],"extra":true}`,
		`{"version":2,"folders":[]}`,
		`{"version":1}`,
		`{"version":1,"folders":[{"id":"x","kind":"other","position":0,"is_hidden":false,"shows_unread_count":true}]}`,
		`{"version":1,"folders":[{"id":"x y","kind":"all","position":0,"is_hidden":false,"shows_unread_count":true}]}`,
		`{"version":1,"folders":[{"id":"","kind":"all","position":0,"is_hidden":false,"shows_unread_count":true}]}`,
		`{"version":1,"folders":[{"id":"x","kind":"custom","position":0,"is_hidden":false,"shows_unread_count":true}]}`,
		`{"version":1,"folders":[{"id":"x","kind":"all","position":0,"is_hidden":false,"shows_unread_count":true,"rules":{"other":true}}]}`,
		`{"version":1,"folders":[{"id":"x","kind":"all","position":"0","is_hidden":false,"shows_unread_count":true}]}`,
		`{"version":1,"folders":[],"deleted_ids":["a b"]}`,
	} {
		refused := request(t, "PUT", path+"io.alkemio.chat_folders", invalid, owner, http.StatusBadRequest)
		require.Equal(t, "M_INVALID_PARAM", convJSONString(t, refused["errcode"]), invalid) // the other preferences answer a schema refusal so
	}
	malformed := request(t, "PUT", path+"io.alkemio.chat_folders", `{"version":`, owner, http.StatusBadRequest)
	require.Equal(t, "M_BAD_JSON", convJSONString(t, malformed["errcode"]))
	request(t, "GET", path+"io.alkemio.chat_folders", "", other, http.StatusForbidden)
	request(t, "PUT", path+"io.alkemio.chat_folders", folders, other, http.StatusForbidden)
}
