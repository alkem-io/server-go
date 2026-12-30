package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestNativeProjectedNodesAdmitRootAndCollapseHiddenAncestors(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	viewer, owner := f.actors[0], f.actors[1]
	var platform, forum uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT platform_id(),id FROM entity WHERE entity_type='forum'`).Scan(&platform, &forum))

	space := func(parent, creator uuid.UUID, name, privacy string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,
 jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,'subspace_invites',false,
 'parent_rights_policy',$4::text,'allow_platform_support_as_admin',false,'visibility','active'),
 CASE WHEN $1=platform_id() THEN (SELECT e.id FROM entity e WHERE e.parent_id=$5 AND e.entity_type='account') END,$5)`,
			parent, "projection-"+uuid.NewString(), name, privacy, creator).Scan(&id))
		return id
	}
	root := space(platform, owner, "Public projection root", "inherit")
	hidden := space(root, owner, "Hidden intermediate", "closed")
	var child uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		var post uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Visible draft',p_created_by=>$2),'text') RETURNING id`,
			hidden, viewer).Scan(&post); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, post); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Visible draft',p_created_by=>$2),'comments') RETURNING id`,
			post, owner).Scan(&child)
	}))
	store := registeredStore(t, pgscope.New(f.pool))
	bound := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})

	rows, err := store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: viewer, RootID: &hidden})
	require.NoError(t, err)
	require.Empty(t, rows, "a readable descendant does not admit a hidden root")
	rows, err = store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: viewer, IDs: []uuid.UUID{child}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, child, rows[0].ID)
	require.True(t, rows[0].Joined)
	require.False(t, rows[0].IsSpace)
	require.Equal(t, "Visible draft", rows[0].Name)
	require.Equal(t, &root, rows[0].ProjectedParentID, "an exact-ID read skips the hidden ancestor")
	require.Nil(t, rows[0].OwningSpaceID, "room context does not disclose its hidden owning space")

	computed := app.NativeComputedStateService{Projection: store, Descendants: store.NativeHierarchy()}
	states, err := computed.RoomComputedState(bound, viewer, []uuid.UUID{root})
	require.NoError(t, err)
	require.Contains(t, states[root].Children, child, "the reciprocal edge appears on a single-parent request")
	require.NotContains(t, states[root].Children, hidden)

	rows, err = store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: viewer, RootID: &forum})
	require.NoError(t, err)
	require.Len(t, rows, 9, "the seeded forum and its eight categories are projected")
	for _, row := range rows {
		require.True(t, row.IsSpace)
		require.True(t, row.Joined)
		require.NotEmpty(t, row.Name)
		if row.ID != forum {
			require.Equal(t, "forum_category", row.EntityType)
			require.Equal(t, &forum, row.ProjectedParentID)
		}
	}

	rows, err = store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: viewer, IDs: []uuid.UUID{}})
	require.NoError(t, err)
	require.Empty(t, rows, "explicit empty IDs do not discover all rooms")
	_, err = store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: viewer})
	require.ErrorIs(t, err, domain.ErrInvalid, "a projection naming no IDs, root or conversation rooms is refused, never the whole platform")
	_, err = store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: owner, RootID: &forum})
	require.ErrorIs(t, err, domain.ErrForbidden)

	t.Run("Classic inherits the same projection and history verdict", func(t *testing.T) {
		assertClassicProjectedRoom(t, f.pool, store, bound, viewer, root, hidden, child)
	})
	t.Run("Classic lazy state and explicit roster use current READ", func(t *testing.T) {
		assertClassicProjectRoster(t, f.pool, store, bound, viewer, child)
	})
}

func assertClassicProjectedRoom(t *testing.T, pool *pgxpool.Pool, store *Store, bound context.Context, viewer, root, hidden, room uuid.UUID) {
	t.Helper()
	var other, event, reply, system uuid.UUID
	require.NoError(t, pool.QueryRow(bound, `SELECT (create_user_graph('projection-peer','projection-peer@example.test',
 'Projection','Peer','Projection peer')->>'user_id')::uuid, (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`).Scan(&other, &system))
	insert := func(parent *uuid.UUID, body string, target *uuid.UUID) {
		t.Helper()
		require.NoError(t, pool.QueryRow(bound, `INSERT INTO message(scope_id,kind_id,sender_id,relation_id,relation_kind,reply_root_id,payload,origin_server_ts)
 SELECT $1,t.id,$2,$3,CASE WHEN $3::uuid IS NOT NULL THEN 'reply' END,$3,
 jsonb_build_object('body',$4::text,'refs',jsonb_build_object('actors',jsonb_build_array($2::uuid),'subjects','[]'::jsonb)),
 COALESCE((SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$1),1)
 FROM attribute_type t WHERE t.namespace='native' AND t.name='text' AND t.kind='message' RETURNING id`,
			room, viewer, parent, body).Scan(target))
	}
	insert(nil, "Visible room message", &event)
	insert(&event, "Visible room reply", &reply)

	ids := matrixclient.MatrixIDs{Server: "projection.test", System: system}
	tokens, err := matrixclient.NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	wire := &matrixclient.SyncRoutes{Tokens: tokens, ThreadReads: store, Logger: zap.NewNop(),
		Envelopes: matrixclient.Envelopes{IDs: ids}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		wire.ConversationStrictRoutes(store, nil)(r)
		wire.ConversationPeekRoutes(store)(r)
	})
	get := func(actor uuid.UUID, path string, status int) string {
		t.Helper()
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
		ctx = matrixclient.WithSession(ctx, matrixclient.Session{ActorID: actor})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client"+path, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, "%s: %s", path, w.Body)
		return w.Body.String()
	}
	named := "/v3/sync?" + url.Values{"io.alkemio.rooms": {ids.Room(root), ids.Room(room), ids.Room(hidden)}}.Encode()
	sync := get(viewer, named, http.StatusOK)
	require.Contains(t, sync, ids.Room(root))
	require.Contains(t, sync, ids.Room(room))
	require.NotContains(t, sync, ids.Room(hidden))
	require.Contains(t, sync, `"type":"m.space.child"`)
	require.Contains(t, sync, `"type":"m.space.parent"`)
	require.Contains(t, sync, `"type":"m.space"`)
	require.NotContains(t, get(other, named, http.StatusOK), ids.Room(room), "a named room still needs READ")

	roomPath := "/rooms/" + url.PathEscape(ids.Room(room))
	anchor := url.PathEscape(matrixclient.Event(event))
	for path, witness := range map[string]struct {
		body   string
		denied int
	}{
		"/v3" + roomPath + "/messages?dir=b":                    {"Visible room message", http.StatusForbidden},
		"/v3" + roomPath + "/event/" + anchor:                   {"Visible room message", http.StatusNotFound},
		"/v1" + roomPath + "/threads":                           {"Visible room message", http.StatusNotFound},
		"/v1" + roomPath + "/relations/" + anchor + "/m.thread": {matrixclient.Event(reply), http.StatusNotFound},
	} {
		require.Contains(t, get(viewer, path, http.StatusOK), witness.body)
		get(other, path, witness.denied)
	}
}

func assertClassicProjectRoster(t *testing.T, pool *pgxpool.Pool, store *Store, bound context.Context, viewer, room uuid.UUID) {
	t.Helper()
	actor := func(prefix string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		email := prefix + "-" + uuid.NewString() + "@test.invalid"
		require.NoError(t, pool.QueryRow(bound, `SELECT (create_user_graph(NULL,$1,'Fixture','Actor','Fixture actor')
  ->>'user_id')::uuid`, email).Scan(&id))
		return id
	}
	poster, moderator, bystander := actor("poster"), actor("moderator"), actor("bystander")
	parked := uuid.Must(uuid.NewV7())
	require.NoError(t, pgx.BeginFunc(bound, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bound, `SELECT create_entity_with_profile('user',platform_id(),NULL,'Historical poster',p_id=>$1,p_created_by=>$1)`, parked); err != nil {
			return err
		}
		_, err := tx.Exec(bound, `INSERT INTO "user"(id,email) VALUES($1,$2)`, parked, uuid.NewString()+"@test.invalid")
		return err
	}))
	for _, sender := range []uuid.UUID{poster, parked} {
		_, err := pool.Exec(bound, `INSERT INTO message(scope_id,kind_id,sender_id,payload,origin_server_ts)
 SELECT $1,t.id,$2,jsonb_build_object('body','Historical post','refs',
   jsonb_build_object('actors',jsonb_build_array($2::uuid),'subjects','[]'::jsonb)),
 COALESCE((SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$1),1)
 FROM attribute_type t WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`, room, sender)
		require.NoError(t, err)
	}
	require.NoError(t, pgx.BeginFunc(bound, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bound, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(bound, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by)
 VALUES($1,'user','scrub',now(),$2)`, parked, captureCore); err != nil {
			return err
		}
		if _, err := tx.Exec(bound, `UPDATE entity SET entity_type='parked_actor' WHERE id=$1`, parked); err != nil {
			return err
		}
		_, err := tx.Exec(bound, `DELETE FROM "user" WHERE id=$1`, parked)
		return err
	}))
	check, err := store.ProjectedNodes(conversationCreateActor(bound, poster), app.ProjectionQuery{ActorID: poster, IDs: []uuid.UUID{room}})
	require.NoError(t, err)
	require.Empty(t, check, "poster no longer has room READ")
	_, err = store.Memberships(bound, app.RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{room}})
	require.ErrorIs(t, err, domain.ErrKindUnbound, "deployments without the evaluator cannot serve roster state")

	hold := func(_ context.Context, _ *BoundStore, rooms []NativeRosterRoom) ([]NativeRosterHolder, error) {
		for _, target := range rooms {
			if target.Room == room {
				require.False(t, target.Messaging, "a comment room asks for moderator exceptions")
				return []NativeRosterHolder{
					{Room: room, Actor: moderator, Privilege: "DELETE_MESSAGE"},
					{Room: room, Actor: moderator, Privilege: "DELETE_MESSAGE"},
				}, nil
			}
		}
		return nil, nil
	}
	store = store.WithNativeRoster(hold)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(bound, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "fixture.test", System: system}
	tokens, err := matrixclient.NewSyncTokens([]byte(strings.Repeat("m", 32)))
	require.NoError(t, err)
	service := &app.NativeSyncService{Snapshots: NativeSyncSnapshots{Store: store, Readers: func(s *Store) app.SyncReaders {
		membership := &app.NativeMembershipService{Repository: s}
		computed := &app.NativeComputedStateService{Projection: s, Descendants: s.NativeHierarchy()}
		return app.SyncReaders{Membership: membership, Projection: s, Profiles: s.NativeSyncProfiles(),
			Renderer: matrixclient.SyncStates{IDs: ids, Computed: matrixclient.ComputedStateEvents{IDs: ids, Source: computed}}}
	}}}
	wire := &matrixclient.SyncRoutes{Tokens: tokens, Sync: service, Logger: zap.NewNop(), Envelopes: matrixclient.Envelopes{IDs: ids}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		wire.ConversationStrictRoutes(store, nil)(r)
		wire.ConversationPeekRoutes(store)(r)
	})
	get := func(actor uuid.UUID, path string, status int) []byte {
		t.Helper()
		ctx := matrixclient.WithSession(conversationCreateActor(t.Context(), actor), matrixclient.Session{ActorID: actor})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client"+path, nil))
		require.Equal(t, status, w.Code, "%s: %s", path, w.Body)
		return w.Body.Bytes()
	}
	roomPath := "/v3/rooms/" + url.PathEscape(ids.Room(room))
	var roster struct{ Chunk []rosterTestEvent }
	require.NoError(t, json.Unmarshal(get(viewer, roomPath+"/members", http.StatusOK), &roster))
	want := []string{ids.User(viewer), ids.User(poster), ids.User(moderator)}
	require.ElementsMatch(t, want, rosterTestMembers(roster.Chunk))
	var state []rosterTestEvent
	require.NoError(t, json.Unmarshal(get(viewer, roomPath+"/state", http.StatusOK), &state))
	require.ElementsMatch(t, want, rosterTestMembers(state))
	get(bystander, roomPath+"/members", http.StatusForbidden)

	for _, limit := range []int{0, 10} {
		filter := url.QueryEscape(fmt.Sprintf(`{"room":{"timeline":{"limit":%d},"state":{"lazy_load_members":true}}}`, limit))
		var sync struct {
			Rooms struct {
				Join map[string]struct {
					State struct{ Events []rosterTestEvent }
				}
			}
		}
		require.NoError(t, json.Unmarshal(get(viewer, "/v3/sync?filter="+filter+"&io.alkemio.rooms="+url.QueryEscape(ids.Room(room)), http.StatusOK), &sync))
		events := sync.Rooms.Join[ids.Room(room)].State.Events
		members := []string{ids.User(viewer)}
		if limit > 0 {
			members = append(members, ids.User(poster))
		}
		require.ElementsMatch(t, members, rosterTestMembers(events), "timeline limit %d", limit)
		found := false
		for _, event := range events {
			if event.Type == "m.room.power_levels" {
				require.Equal(t, 50, event.Content.Users[ids.User(moderator)])
				found = true
			}
		}
		require.True(t, found, "the moderator remains in power state")
	}
}

type rosterTestEvent struct {
	Type     string
	StateKey string `json:"state_key"`
	Content  struct{ Users map[string]int }
}

func rosterTestMembers(events []rosterTestEvent) []string {
	var ids []string
	for _, event := range events {
		if event.Type == "m.room.member" {
			ids = append(ids, event.StateKey)
		}
	}
	return ids
}
