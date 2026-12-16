package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/antst/go-yjs/protocol"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	coreconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Each collaborator connection's first content change on a whiteboard records one activity as its
// editor in the transaction of the first save attempt carrying it; a refused save publishes nothing and consumes it (at
// most once), a later change on the same connection records nothing, a reconnect records again, and a read-only viewer and
// an internal-API edit record nothing. The activity names the edited board: a contribution whiteboard and a callout's
// framing whiteboard each record their own kind, the callout's response-default board none. A guest contributor admitted
// by the board's courtesy offer, with no space membership, records like any editor. Witnessed in the public feed.
func TestWhiteboardContentModifiedActivityOverWebSocket(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	f := seedBoards(t, pool)
	editorA, editorB, viewer, space, board, framing, template := f.editorA, f.editorB, f.viewer, f.space, f.board, f.framing, f.template
	guest, verdicts := guestContributor(t, pool, space, board)

	core := authzStub(t, viewer, guest, verdicts)
	collab, err := New(ctx, eventConfig(t, pool, core.URL), zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(collab.Close)
	public, private := httptest.NewServer(collab.Handler), httptest.NewServer(collab.MemoHandler)
	t.Cleanup(public.Close)
	t.Cleanup(private.Close)
	feed := publicActivityFeed(t, pool, space, editorB)

	type socket struct {
		conn     *websocket.Conn
		controls chan string
	}
	dial := func(actor, document uuid.UUID) socket {
		conn, upgrade, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(public.URL, "http")+"/collab/"+document.String()+"?type=whiteboard",
			&websocket.DialOptions{HTTPHeader: http.Header{"X-Alkemio-Actor-Id": {actor.String()}}})
		require.NoError(t, err)
		if upgrade.Body != nil {
			require.NoError(t, upgrade.Body.Close())
		}
		s := socket{conn: conn, controls: make(chan string, 256)}
		go func() { // the room's save outcomes, as a client sees them
			for {
				_, frame, err := conn.Read(ctx)
				if err != nil {
					return
				}
				for _, kind := range []string{"saved", "save-error"} {
					if bytes.Contains(frame, []byte(`"kind":"`+kind+`"`)) {
						s.controls <- kind
					}
				}
			}
		}()
		return s
	}
	await := func(s socket, kind string) {
		t.Helper()
		for deadline := time.After(10 * time.Second); ; {
			select {
			case got := <-s.controls:
				if got == kind {
					return
				}
			case <-deadline:
				t.Fatalf("no %s control", kind)
			}
		}
	}
	change := func(s socket) { require.NoError(t, writeBoardChange(t, s.conn)) }
	facts := func() (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox
 WHERE kind IN ('activity.whiteboard.content.modified.v1','activity.whiteboard.framing.content.modified.v1')`).Scan(&n))
		return n
	}
	settle := func(want map[string]int) {
		t.Helper()
		require.Eventually(t, func() bool { return maps.Equal(feed(), want) }, 15*time.Second, 100*time.Millisecond)
		time.Sleep(time.Second) // nothing more arrives
		require.Equal(t, want, feed())
	}
	key := func(document, actor uuid.UUID) string { return document.String() + " " + actor.String() }

	a, b := dial(editorA, board), dial(editorB, board)
	change(a)
	change(a) // a second change on the same connection records nothing more
	change(b)
	reader := dial(viewer, board)
	change(reader)         // a read-only viewer's write is refused and records nothing
	await(a, "save-error") // the board has no content file yet, so the save is refused
	require.Zero(t, facts(), "a refused save publishes nothing")
	settle(map[string]int{})
	for i, document := range []uuid.UUID{board, framing, template} {
		attachContent(t, pool, document, editorA, i)
	}
	await(a, "saved") // the retried save succeeds; the refused attempt consumed both edits (at most once, as legacy)
	settle(map[string]int{})
	require.NoError(t, a.conn.Close(websocket.StatusNormalClosure, "")) // b stays: the room keeps a member
	a, b2 := dial(editorA, board), dial(editorB, board)
	change(a)
	change(b2)
	await(a, "saved") // the successful save records each new connection's edit once
	settle(map[string]int{key(board, editorA): 1, key(board, editorB): 1})
	require.NoError(t, a.conn.Close(websocket.StatusNormalClosure, ""))
	a = dial(editorA, board)
	change(a) // a reconnect records again
	await(a, "saved")
	settle(map[string]int{key(board, editorA): 2, key(board, editorB): 1})
	edit, err := http.Post(private.URL+"/internal/whiteboards/"+board.String()+"/edit", "application/json",
		strings.NewReader(`{"actor":"`+editorB.String()+`","operations":[{"op":"addText","text":"internal"}]}`))
	require.NoError(t, err)
	var outcome service.WhiteboardEditResult
	require.NoError(t, json.NewDecoder(edit.Body).Decode(&outcome))
	require.NoError(t, edit.Body.Close())
	require.Equal(t, service.WhiteboardEditSuccess, outcome.Outcome)
	frame, defaults := dial(editorA, framing), dial(editorA, template)
	change(defaults) // the callout's response-default board records nothing, and never names the framing board
	await(defaults, "saved")
	change(frame) // the callout's framing whiteboard records its own kind, naming itself
	await(frame, "saved")
	settle(map[string]int{key(board, editorA): 2, key(board, editorB): 1, key(framing, editorA): 1}) // the internal edit recorded nothing
	visitor := dial(guest, board)
	change(visitor) // a guest contributor, with no space membership, records like any editor
	await(visitor, "saved")
	// The feed shows the guest's activity on the board; a member does not read the guest actor, so it is not hydrated.
	settle(map[string]int{key(board, editorA): 2, key(board, editorB): 1, key(framing, editorA): 1, key(board, uuid.Nil): 1})
	var byGuest int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM activity WHERE type='whiteboard-content-modified' AND actor_id=$1 AND subject_id=$2`,
		guest, board).Scan(&byGuest))
	require.Equal(t, 1, byGuest, "the materialized activity names the guest")
	for _, s := range []socket{a, b, b2, reader, frame, defaults, visitor} {
		_ = s.conn.Close(websocket.StatusNormalClosure, "")
	}
}

// eventConfig runs collaboration on this database's PostgreSQL metadata and the test broker, with header identity, saves
// debounced 100 ms and every verdict asked of the Core at coreURL.
func eventConfig(t *testing.T, pool *pgxpool.Pool, coreURL string) *config.Config {
	t.Helper()
	dbURL, err := url.Parse(coreconfig.IntegrationDatabaseURL())
	require.NoError(t, err)
	dbURL.Path = "/" + pool.Config().ConnConfig.Database
	cfg := standaloneConfig()
	cfg.Limits.SaveDebounceMillis = 100
	cfg.MetadataStore = config.MetadataStorePostgres
	cfg.DB = coreconfig.DB{URL: dbURL.String(), TransactionTimeout: 10 * time.Second}
	cfg.NATSURL = os.Getenv("NATS_URL")
	cfg.AuthMode, cfg.AuthZMode, cfg.Auth.ActorIDHeader = config.AuthModeHeader, config.AuthZModeEval, "X-Alkemio-Actor-Id"
	cfg.AuthZEval = config.AuthZEvalConfig{ServiceURL: coreURL, BreakerFailureThreshold: 3, BreakerTimeoutSeconds: 5, BreakerHalfOpenMaxReqs: 1}
	return cfg
}

type boardFixture struct{ editorA, editorB, viewer, space, board, framing, template uuid.UUID }

// seedBoards creates a published callout in a multi-user space with its framing and response-default whiteboards and a
// published response post holding a contribution whiteboard; both editors and the viewer are members.
func seedBoards(t *testing.T, pool *pgxpool.Pool) (f boardFixture) {
	t.Helper()
	ctx := t.Context()
	user := func(handle string) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph($1,$1||'@test.invalid','Test',$1,$1)->>'user_id')::uuid`, handle).Scan(&id))
		return id
	}
	f.editorA, f.editorB, f.viewer = user("board-editor-a"), user("board-editor-b"), user("board-viewer")
	var account, callout, response uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.editorA).Scan(&account))
	require.NoError(t, pgx.BeginFunc(app.WithActor(ctx, app.ActorContext{Requester: f.editorA, Effective: f.editorA}), pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: f.editorA, Effective: f.editorA}); err != nil {
			return err
		}
		post := func(parent uuid.UUID, responses string, into *uuid.UUID) error {
			if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,response_policy)
 VALUES(create_entity_with_profile('post',$1,NULL,'Board callout',p_created_by=>$2),'document',NULLIF($3::text,'')::authz_entity_kind,
 CASE WHEN $3::text='document' THEN '{"allowed_document_types":["excalidraw"]}'::jsonb ELSE '{}' END) RETURNING id`,
				parent, f.editorA, responses).Scan(into); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, *into)
			return err
		}
		whiteboard := func(parent uuid.UUID, role string, into *uuid.UUID) error {
			return tx.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) VALUES(create_entity_with_profile('document',$1,NULL,'Board',
 p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw',$3) RETURNING id`, parent, f.editorA, role).Scan(into)
		}
		for _, step := range []func() error{
			func() error {
				_, err := tx.Exec(ctx, `SELECT set_write_actor($1)`, f.editorA)
				return err
			},
			func() error {
				return tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'board-activity','Board activity',
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":true,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>$1,p_created_by=>$2)`, account, f.editorA).Scan(&f.space)
			},
			func() error { // two editors at once need the space's multi-user whiteboard entitlement
				_, err := tx.Exec(ctx, `WITH plan AS (INSERT INTO license_plan(name,scope) VALUES('board-multi-user','space') RETURNING id),
 flag AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-whiteboard-multi-user' FROM plan)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
				return err
			},
			func() error { return post(f.space, "document", &callout) },
			func() error { return whiteboard(callout, "content", &f.framing) },
			func() error { return whiteboard(callout, "response_default", &f.template) },
			func() error { return post(callout, "", &response) },
			func() error { return whiteboard(response, "content", &f.board) },
		} {
			if err := step(); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$4,'member'),($2,$4,'member'),($3,$4,'member') ON CONFLICT DO NOTHING`,
			f.editorA, f.editorB, f.viewer, f.space)
		return err
	}))
	return f
}

// writeBoardChange sends one new rectangle as a Yjs update, the change an editor's client makes.
func writeBoardChange(t *testing.T, conn *websocket.Conn) error {
	t.Helper()
	scene := ycrdt.NewDoc("editor")
	defer scene.Destroy()
	id := uuid.NewString()
	element := ycrdt.NewYMap(nil)
	scene.GetMap("elements").Set(id, element)
	element.Set("id", id)
	element.Set("type", "rectangle")
	update, err := ycrdt.EncodeStateAsUpdate(scene, nil)
	require.NoError(t, err)
	return conn.Write(t.Context(), websocket.MessageBinary, protocol.EncodeUpdate(update))
}

// authzStub answers core's /internal/authz/entity: every member reads, the editors also update, the viewer only reads,
// and the guest and every real actor get core's own verdict on their credentials.
func authzStub(t *testing.T, viewer, guest uuid.UUID, verdicts *app.EntityAuthzCheckService, realActors ...uuid.UUID) *httptest.Server {
	t.Helper()
	core := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var check app.EntityAuthzCheckRequest
		if json.NewDecoder(r.Body).Decode(&check) != nil || r.URL.Path != "/internal/authz/entity" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		allowed := check.Privilege == "READ" || check.Actor != viewer
		if check.Actor == guest || slices.Contains(realActors, check.Actor) {
			admitted, err := verdicts.Check(r.Context(), check)
			allowed = admitted && err == nil
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"allowed": allowed})
	}))
	core.Config.Protocols = new(http.Protocols)
	core.Config.Protocols.SetUnencryptedHTTP2(true)
	core.Start()
	t.Cleanup(core.Close)
	return core
}

// guestContributor admits an anonymous visitor through the board's courtesy offer, the call POST /api/auth/offers/exchange
// makes (internal/adapter/http/public_alias.go:56-60, app.OfferService.Exchange): a guest actor holding guest-contributor
// on the board and no space role. It returns the guest and core's verdict service, which admits its edit by that grant.
func guestContributor(t *testing.T, pool *pgxpool.Pool, space, board uuid.UUID) (uuid.UUID, *app.EntityAuthzCheckService) {
	t.Helper()
	ctx := t.Context()
	store, _, system := coreStore(t, pool)
	_, err := pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `WITH spine AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
  VALUES(gen_random_uuid(),'membership_request',$1,$2) RETURNING id),
 request AS (INSERT INTO membership_request(id,kind,state,machine,roles,token_hash,expires_at)
  SELECT id,'membership_offer','open','membership_request:offer',ARRAY['guest-contributor']::authz_credential_role[],
   sha256(gen_random_bytes(32)),now()+interval '1 day' FROM spine RETURNING id)
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT id,'membership_request','lifecycle_state','membership_request:offer',ROW('string',NULL,NULL,'open')::authz_scalar FROM request`,
		board, system)
	require.NoError(t, err)
	rdb := goredis.NewClient(&goredis.Options{Addr: os.Getenv("REDIS_ADDR")})
	t.Cleanup(func() { _ = rdb.Close() })
	offers := app.OfferService{Repository: store, Sessions: redisadapter.NewStore(rdb, time.Hour, time.Hour),
		Policy: session.Policy{GuestIdleTTL: time.Hour, GuestAbsoluteTTL: time.Hour}, CoreServiceActor: system}
	exchange, err := offers.Exchange(app.WithActor(ctx, app.ActorContext{Anonymous: true}), "", board)
	require.NoError(t, err)
	require.Equal(t, board, exchange.Target)
	var member bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2)`,
		exchange.Actor, space).Scan(&member))
	require.False(t, member, "the guest holds no space membership")
	return exchange.Actor, &app.EntityAuthzCheckService{Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}}
}

// attachContent gives a whiteboard its content file, the precondition of a successful save.
func attachContent(t *testing.T, pool *pgxpool.Pool, document, actor uuid.UUID, i int) {
	t.Helper()
	file := uuid.New()
	hash := sha256.Sum256(file[:])
	_, err := pool.Exec(t.Context(), `WITH stored AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,36,true) RETURNING content_hash),
 attached AS (INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
  SELECT $3,entity_bucket($4),content_hash,'image/png',36,'board.png','{"format":"image/png","format_version":1}',$5 FROM stored RETURNING id)
 UPDATE document SET content_file_id=(SELECT id FROM attached) WHERE id=$4`, hash[:], fmt.Sprintf("%x-%d", hash, i), file, document, actor)
	require.NoError(t, err)
}

// publicActivityFeed reads activity(space:) over GraphQL as the reader, after the outbox relay and the activity consumer
// carry each committed fact through JetStream: whiteboard activity rows counted by subject and actor.
func publicActivityFeed(t *testing.T, pool *pgxpool.Pool, space, reader uuid.UUID) func() map[string]int {
	t.Helper()
	ctx := t.Context()
	store, registry, system := coreStore(t, pool)
	broker, err := natsadapter.Connect(ctx, os.Getenv("NATS_URL"), zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = broker.Close(context.WithoutCancel(ctx)) })
	var bindings []kind.Binding
	for _, binding := range registry.Bindings {
		if binding.Owner == "core" && binding.Handler == app.ActivityHandlerName {
			bindings = append(bindings, binding)
		}
	}
	consumer, err := broker.Consumer(ctx, bindings[0].Capability, bindings, app.NewActivityConsumer(store, system, zap.NewNop()), store, []time.Duration{time.Second})
	require.NoError(t, err)
	running, stop := context.WithCancel(app.WithActor(ctx, app.ActorContext{Requester: system, Effective: system}))
	done := make(chan struct{})
	go func() { _ = consumer.Run(running); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	relayOutbox(t, pool, store, system, space)
	subtree := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: subtree, ActivityRead: &app.ActivityRead{Repo: store, Reader: subtree}}}}), true, false)
	body, err := json.Marshal(map[string]any{"variables": map[string]any{"space": space},
		"query": `query($space:UUID){activity(space:$space,types:["whiteboard-content-modified"],first:50){edges{node{actor{id} subject{id}}}}}`})
	require.NoError(t, err)
	return func() map[string]int {
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: reader, Effective: reader}),
			http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var page struct {
			Data struct {
				Activity struct {
					Edges []struct {
						Node struct{ Actor, Subject struct{ ID uuid.UUID } }
					}
				}
			}
			Errors []any
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
		require.Empty(t, page.Errors, response.Body.String())
		rows := map[string]int{}
		for _, edge := range page.Data.Activity.Edges {
			rows[edge.Node.Subject.ID.String()+" "+edge.Node.Actor.ID.String()]++
		}
		return rows
	}
}

// coreStore opens the store Core runs on this database, with its kind registry, and Core's service actor.
func coreStore(t *testing.T, pool *pgxpool.Pool) (*postgres.Store, postgres.RegistryData, uuid.UUID) {
	t.Helper()
	store := postgres.NewStore(pgscope.New(pool), coreconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	system, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	return store, registry, system
}

// relayOutbox publishes the database's committed outbox rows to JetStream until the test ends, as Core's relay does.
// Outbox ids of this database start at an offset of their own, as the stream suppresses a message id it has seen.
func relayOutbox(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, system, offset uuid.UUID) {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	_, err := pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'),('x'||substr(md5($1::text),1,12))::bit(48)::bigint*1000+1,false)`, offset.String())
	require.NoError(t, err)
	broker, err := natsadapter.Connect(ctx, os.Getenv("NATS_URL"), zap.NewNop())
	require.NoError(t, err)
	running, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay := &app.RelayService{Store: store, Publisher: broker}
		for running.Err() == nil {
			_, _ = relay.Run(running)
			time.Sleep(50 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { stop(); <-done; _ = broker.Close(context.WithoutCancel(ctx)) })
}
