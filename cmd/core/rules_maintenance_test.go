package main

import (
	"bytes"
	"encoding/json"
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

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Rules maintenance 0006: each actor's reads of each fixture room, over Matrix and GraphQL.
func TestRulesMaintenance0006(t *testing.T) {
	ctx := t.Context()
	coreUploadKey(t)
	pool := testkit.RegistryDatabase(t)
	users, _, rooms, events := rulesMaintenanceFixture(t, pool)

	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	principals := matrixMediaStackPrincipals{}
	for name, u := range users {
		p := app.MatrixPrincipal{Subject: u.ext, RequesterID: u.id, EffectiveID: u.id, DeviceID: "RM-" + strings.ToUpper(name),
			ClientID: "element-web", ConsentRequestID: uuid.New()}
		grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID},
			RequesterID: p.RequesterID, EffectiveID: p.EffectiveID, Subject: p.Subject, DeviceID: p.DeviceID}
		actor := app.WithActor(ctx, app.ActorContext{Requester: u.id, Effective: u.id})
		_, err := store.DeviceGrants().ClaimDeviceGrant(actor, grant)
		require.NoError(t, err)
		require.NoError(t, store.DeviceGrants().PromoteDeviceGrant(actor, grant))
		principals[name] = p
	}
	system, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	cookies := &middleware.SessionConfig{Store: redisadapter.NewStore(redis, time.Hour, time.Hour),
		CookieName: "alkemio-rm", Key: []byte(strings.Repeat("s", 32)), IdleTTL: time.Hour}
	cfg := &config.Config{Identity: config.Identity{PublicBaseURL: "https://platform.test"},
		Matrix: config.Matrix{ServerName: "platform.test", PublicHomeserverURL: "https://platform.test", MaxRequestBytes: 1 << 20,
			Sync: config.MatrixSync{TokenKey: strings.Repeat("ef", 32), MaxWait: time.Second, DBSlots: 8}}}
	routes, err := conversationMatrixRoutes(ctx, cfg, buildAuthConfig(ctx, cfg, store, cookies), store, source, redis, system, principals, nil, noHubOrigins{}, zap.NewNop())
	require.NoError(t, err)
	router := chi.NewRouter()
	routes.mount(router, zap.NewNop())
	entry := forwardMatrixTestRequests(router, router, false)
	ids := matrixclient.MatrixIDs{Server: "platform.test"}
	matrix := func(who, path string) (int, string) {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client"+path, nil)
		r.Header.Set("Authorization", "Bearer "+who)
		res := httptest.NewRecorder()
		entry.ServeHTTP(res, r)
		return res.Code, res.Body.String()
	}

	gcfg := &config.Config{}
	gcfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	gcfg.Public.Boot.AuthProviders = []string{}
	gcfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},` +
		`{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	gcfg.Public.Boot.Storage.MaxFileSize = 1 << 20
	services, err := buildSpacesServices(ctx, pool, store, gcfg, zap.NewNop())
	require.NoError(t, err)
	served := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: gcfg},
		Directives: resolver.Directives()}), false, false)
	graphql := func(who, query string, room uuid.UUID) string {
		body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"room": room}})
		require.NoError(t, err)
		u := users[who]
		r := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: u.id, Effective: u.id}), http.MethodPost, "/graphql", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		served.ServeHTTP(res, r)
		return res.Body.String()
	}

	const mentionQuery = `query($room:UUID!){mentionCandidates(room:$room,prefix:"rm",first:20){edges{node{id}}}}`
	reads := func(who, space string, readable bool) {
		t.Helper()
		room, text := ids.Room(rooms[space]), "fixture text "+space
		_, sync := matrix(who, "/v3/sync?timeout=0&io.alkemio.rooms="+url.QueryEscape(room))
		require.Equal(t, readable, strings.Contains(sync, room), "%s sync lists %s", who, space)
		require.Equal(t, readable, strings.Contains(sync, text), "%s sync carries %s text", who, space)
		path := "/v3/rooms/" + url.PathEscape(room)
		event := url.PathEscape(matrixclient.Event(events[space]))
		code, body := matrix(who, path+"/messages?dir=b")
		require.Equal(t, readable, code == http.StatusOK && strings.Contains(body, text), "%s messages %s: %d", who, space, code)
		code, body = matrix(who, path+"/event/"+event)
		require.Equal(t, readable, code == http.StatusOK && strings.Contains(body, text), "%s event %s: %d", who, space, code)
		code, body = matrix(who, path+"/context/"+event)
		require.Equal(t, readable, code == http.StatusOK && strings.Contains(body, text), "%s context %s: %d", who, space, code)
		node := graphql(who, `query($room:UUID!){node(id:$room){id ... on Room{kind}}}`, rooms[space])
		require.Equal(t, readable, strings.Contains(node, `"kind":"UPDATES"`), "%s node %s: %s", who, space, node)
		mentions := graphql(who, mentionQuery, rooms[space])
		require.Equal(t, readable, !strings.Contains(mentions, `"FORBIDDEN"`), "%s mentionCandidates %s: %s", who, space, mentions)
	}
	listsD := func(space string) bool {
		return strings.Contains(graphql("c", mentionQuery, rooms[space]), `"id":"`+users["d"].id.String()+`"`)
	}
	reads("d", "s4", false)
	for _, who := range []string{"a", "b", "c"} {
		reads(who, "s4", true)
	}
	require.False(t, listsD("s4"), "d is not listed for s4")
	reads("d", "s1", true)
	require.True(t, listsD("s1"), "d is listed for s1")
	reads("d", "s3", false)
	reads("b", "s3", false)
	reads("a", "s3", true)
}

type fixtureActor struct{ id, ext, account uuid.UUID }

// rulesMaintenanceFixture creates four actors and four spaces, each with one room holding one message.
func rulesMaintenanceFixture(t *testing.T, pool *pgxpool.Pool) (users map[string]fixtureActor, spaces, rooms, events map[string]uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	users = map[string]fixtureActor{}
	for _, name := range []string{"a", "b", "c", "d"} {
		u := fixtureActor{ext: uuid.New()}
		handle := "rm-" + name + "-" + uuid.NewString()[:6]
		require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
			FROM create_user_graph($1,$2,'Fixture','Actor',$1,$3) g`, handle, handle+"@example.test", u.ext).Scan(&u.id, &u.account))
		users[name] = u
	}
	owner := users["a"].id
	defs := []struct{ name, parent, policy string }{{"s1", "", "inherit"}, {"s2", "", "closed"},
		{"s3", "s2", "closed"}, {"s4", "s2", "inherit"}}
	spaces, rooms, events = map[string]uuid.UUID{}, map[string]uuid.UUID{}, map[string]uuid.UUID{}
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: owner, Effective: owner}); err != nil {
			return err
		}
		for _, d := range defs {
			var id uuid.UUID
			handle := "rm-" + strings.ToLower(d.name) + "-" + uuid.NewString()[:6]
			if d.parent == "" {
				if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,$1,
					jsonb_build_object('allow_subspaces',true,'allow_callouts',true,'inherit_membership',true,'subspace_invites',false,
					'parent_rights_policy',$2::text,'allow_platform_support_as_admin',false,'visibility','active'),p_account=>$3,p_created_by=>$4)`,
					handle, d.policy, users["a"].account, owner).Scan(&id); err != nil {
					return err
				}
			} else if err := tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,$2,
				jsonb_build_object('parent_rights_policy',$3::text,'visibility','active','allow_callouts',true,'inherit_membership',true),p_created_by=>$4)`,
				spaces[d.parent], handle, d.policy, owner).Scan(&id); err != nil {
				return err
			}
			spaces[d.name] = id
			var room uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO room(id,kind)
				VALUES(create_entity_with_profile('room',$1,NULL,'Fixture room',p_created_by=>$2),'updates') RETURNING id`, id, owner).Scan(&room); err != nil {
				return err
			}
			rooms[d.name] = room
		}
		members := map[string][]string{"b": {"s2"}, "c": {"s2", "s4"}}
		for who, names := range members {
			for _, s := range names {
				if _, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, users[who].id, spaces[s]); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	for _, d := range defs {
		events[d.name] = convImportedText(t, pool, rooms[d.name], owner, time.Now().UnixMilli(), "fixture text "+d.name)
	}
	return users, spaces, rooms, events
}
