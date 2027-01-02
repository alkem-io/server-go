package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A sliding connection continuing from its position reads only the rooms changed since, as classic does (#22): an idle
// poll reads no room state, and after a message in one room it reads that room alone, leaving the delivery record as
// it was. The lists stay in activity order from the activity the scope read gives each kept room, also for a room outside
// the window, a kept room's recorded peers still bring their presence, and a change of the rooms' config reads them
// again once.
func TestSlidingSyncOverHTTPReadsOnlyChangedRooms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	peer, viewer, _ := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: registeredStore(t, pgscope.New(pool))}
	post := func(room uuid.UUID, at int64) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,$3,'{"body":"Keep","refs":{"actors":[],"subjects":[]}}' FROM attribute_type t
 WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`, room, peer, at)
		require.NoError(t, err)
	}
	var rooms [2]uuid.UUID
	for i := range rooms {
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, peer), app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
		require.NoError(t, err)
		rooms[i] = room
		post(room, int64(1000*(i+1)))
	}
	older, newer := rooms[0], rooms[1]

	trace := &writeEntryTrace{}
	config := pool.Config()
	config.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced)).WithNativeRoster(ReadNativeRosterHolders)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "keep.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens,
		Logger: zap.NewNop(), MaxRequestBytes: 65536, RoomTags: store, Preferences: store, Deliveries: store,
		Presence: store, MaxTimeout: 30 * time.Second}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.Sliding(r, store, nil, nil) })
	session := func(actor uuid.UUID) context.Context {
		actorCtx := conversationCreateActor(ctx, actor)
		identity, _ := app.MessageIdentityFrom(actorCtx)
		identity.DeviceID = "keep-fixture"
		return matrixclient.WithSession(app.WithMessageIdentity(actorCtx, identity),
			matrixclient.Session{ActorID: actor, DeviceID: identity.DeviceID, Authority: identity.Authority})
	}
	viewing := session(viewer)
	type reply struct {
		Pos   string
		Lists map[string]struct {
			Ops []struct {
				RoomIDs []string `json:"room_ids"`
			}
		}
		Rooms map[string]struct {
			Timeline []json.RawMessage
		}
		Extensions map[string]json.RawMessage
	}
	var named string // the rooms the connection names, as a JSON list
	sync := func(pos, window, requiredState string) (reply, map[string]int) {
		t.Helper()
		trace.mu.Lock()
		trace.queries = nil
		trace.mu.Unlock()
		body := `{"conn_id":"` + window + `","lists":{"all":{"ranges":[[0,` + window + `]],"timeline_limit":1,"required_state":` +
			requiredState + `}},"extensions":{"org.continuwuity.presence_v2.msc4559.presence":{"enabled":true}}`
		if named != "" {
			body += `,"io.alkemio.rooms":` + named
		}
		body += "}"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(viewing, http.MethodPost,
			"/_matrix/client/unstable/org.matrix.simplified_msc3575/sync?pos="+url.QueryEscape(pos), strings.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out reply
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		counts := make(map[string]int)
		trace.mu.Lock()
		defer trace.mu.Unlock()
		for _, sql := range trace.queries {
			if name, ok := strings.CutPrefix(sql, "-- name: "); ok {
				counts[strings.Fields(name)[0]]++
			}
		}
		return out, counts
	}
	order := func(out reply) []string { return out.Lists["all"].Ops[0].RoomIDs }
	records := func() (values []string) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT a.value::text FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='native' AND t.kind='actor_state' AND t.name='sync_delivery' ORDER BY a.state_key`, viewer)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			values = append(values, value)
		}
		require.NoError(t, rows.Err())
		return values
	}
	roomState := func(counts map[string]int) int {
		return counts["NativeProjectedNodes"] + counts["NativeSyncConversationRooms"] + counts["NativeRosterCandidates"] +
			counts["NativeSyncUnread"] + counts["NativeSyncConversationTimeline"]
	}
	const names, all = `[["m.room.name",""]]`, "9"

	top, _ := sync("", "0", names) // a second connection, whose window shows the newest room alone
	require.Len(t, top.Rooms, 1)
	top, counts := sync(top.Pos, "0", names)
	require.Zero(t, roomState(counts), "a room the window never showed is kept: %v", counts)

	first, _ := sync("", all, names)
	require.Len(t, first.Rooms, 2)
	require.Equal(t, []string{ids.Room(newer), ids.Room(older)}, order(first))

	idle, counts := sync(first.Pos, all, names)
	require.Empty(t, idle.Rooms)
	require.Zero(t, roomState(counts), "an idle poll reads no room state: %v", counts)
	require.Equal(t, []string{ids.Room(newer), ids.Room(older)}, order(idle), "kept rooms keep their list place")

	post(older, 3000)
	held := records()
	changed, counts := sync(idle.Pos, all, names)
	require.Equal(t, []string{ids.Room(older)}, func() []string {
		out := make([]string, 0, len(changed.Rooms))
		for id := range changed.Rooms {
			out = append(out, id)
		}
		return out
	}(), "only the changed room is sent")
	require.Len(t, changed.Rooms[ids.Room(older)].Timeline, 1)
	require.Equal(t, 1, counts["NativeSyncConversationRooms"], "the changed room alone is read")
	require.Equal(t, []string{ids.Room(older), ids.Room(newer)}, order(changed))
	require.Equal(t, held, records(), "a poll that delivers a message leaves the delivery record as it was")

	after, counts := sync(changed.Pos, all, names)
	require.Empty(t, after.Rooms)
	require.Zero(t, roomState(counts), "an idle poll reads no room state: %v", counts)
	require.Equal(t, []string{ids.Room(older), ids.Room(newer)}, order(after), "the position keeps the new activity")

	w := httptest.NewRecorder() // the peer comes online
	router.ServeHTTP(w, httptest.NewRequestWithContext(session(peer), http.MethodPost,
		"/_matrix/client/unstable/org.matrix.simplified_msc3575/sync", strings.NewReader(`{"conn_id":"peer"}`)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	online, counts := sync(after.Pos, all, names)
	require.Zero(t, roomState(counts), "an idle poll reads no room state: %v", counts)
	presence := string(online.Extensions["org.continuwuity.presence_v2.msc4559.presence"])
	require.Contains(t, presence, ids.User(peer), "a kept room's recorded peer brings its presence")
	require.Contains(t, presence, "online")

	moved, _ := sync(top.Pos, "0", names)
	require.Equal(t, []string{ids.Room(older)}, order(moved), "the older room, now newest, enters the window")
	left, counts := sync(moved.Pos, "0", names)
	require.Zero(t, roomState(counts), "a room that left the window is kept: %v", counts)
	require.Equal(t, []string{ids.Room(older)}, order(left))

	const topics = `[["m.room.name",""],["m.room.topic",""]]`
	reconfigured, counts := sync(online.Pos, all, topics)
	require.Equal(t, 1, counts["NativeSyncConversationRooms"], "a changed config reads the rooms again")
	require.Equal(t, []string{ids.Room(older), ids.Room(newer)}, order(reconfigured))
	_, counts = sync(reconfigured.Pos, all, topics)
	require.Zero(t, roomState(counts), "then they are kept again: %v", counts)

	// A room the connection names, a space the reader belongs to, is read again on every poll and keeps the list place of
	// its own activity (its creation, for a space): a newer message in a chat leaves it first, as the full read listed it.
	var host, account, space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM (SELECT create_user_graph(NULL,$1,'Host','Host','Host') g) x`,
		uuid.NewString()+"@example.test").Scan(&host, &account))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'named-'||left(gen_random_uuid()::text,8),'Named',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 $1,$2)`, account, host).Scan(&space))
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, viewer, space)
	require.NoError(t, err)
	named = `["` + ids.Room(space) + `"]`
	start, _ := sync("", "8", names)
	require.Equal(t, []string{ids.Room(space), ids.Room(older), ids.Room(newer)}, order(start), "the named space, created last, is listed first")
	post(newer, 9000)
	next, _ := sync(start.Pos, "8", names)
	require.Equal(t, []string{ids.Room(space), ids.Room(newer), ids.Room(older)}, order(next), "the named room keeps its place after a change elsewhere")
}
