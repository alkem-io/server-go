package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// matrixRowTrace counts the rows each named statement returns, per statement name.
type matrixRowTrace struct {
	postgres.SQLTracer
	mu   sync.Mutex
	rows map[string][]int64
}

type matrixRowKey struct{}

func (m *matrixRowTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(m.SQLTracer.TraceQueryStart(ctx, conn, data), matrixRowKey{}, pgscope.StatementName(data.SQL))
}

func (m *matrixRowTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	name, _ := ctx.Value(matrixRowKey{}).(string)
	m.mu.Lock()
	m.rows[name] = append(m.rows[name], data.CommandTag.RowsAffected())
	m.mu.Unlock()
	m.SQLTracer.TraceQueryEnd(ctx, conn, data)
}

func (m *matrixRowTrace) take() map[string][]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.rows
	m.rows = map[string][]int64{}
	return rows
}

func matrixTracedStore(t *testing.T, pool *pgxpool.Pool) (*postgres.Store, *matrixRowTrace) {
	t.Helper()
	trace := &matrixRowTrace{rows: map[string][]int64{}}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	source := pgscope.New(traced)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	return store.WithNativeRoster(postgres.ReadNativeRosterHolders), trace
}

func matrixActorRequest(t *testing.T, router http.Handler, actor uuid.UUID, method, path, body string) map[string]json.RawMessage {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	ctx = app.WithMessageIdentity(ctx, app.MessageIdentity{DeviceID: "page-reads", Transport: app.MessageTransportMatrix,
		Authority: app.MessageAuthorityPlatformSession})
	ctx = matrixclient.WithSession(ctx, matrixclient.Session{ActorID: actor, DeviceID: "page-reads", Authority: app.MessageAuthorityPlatformSession})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, method, "/_matrix/client"+path, strings.NewReader(body)))
	require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
	var out map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out
}

// A hierarchy page reads the rooms it serves, not the root's whole subtree (alkem-io/server-go#237). The root holds 621
// readable discussion rooms, interleaved with 69 rooms under a subspace the viewer cannot read, and one readable room
// below that subspace that collapses to the root. The pages equal the previous implementation's answer: the breadth-first
// order of the whole projected subtree, with every row's children_state.
func TestHierarchyPageReadsOnlyItsRoomsOverMatrix(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	suffix := uuid.NewString()
	var viewer, owner, root, hidden, system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Hierarchy','Viewer','Hierarchy viewer')->>'user_id')::uuid,
	 (create_user_graph(NULL,$2,'Hierarchy','Owner','Hierarchy owner')->>'user_id')::uuid,
	 (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		"hierarchy-viewer-"+suffix+"@example.test", "hierarchy-owner-"+suffix+"@example.test").Scan(&viewer, &owner, &system))
	space := func(parent uuid.UUID, handle, policy string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,
	 jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,'subspace_invites',false,
	 'parent_rights_policy',$4::text,'allow_platform_support_as_admin',false,'visibility','active'),
	 CASE WHEN $1=platform_id() THEN (SELECT e.id FROM entity e WHERE e.parent_id=$5 AND e.entity_type='account') END,$5)`,
			parent, handle, "Hierarchy "+policy, policy, owner).Scan(&id))
		return id
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&root))
	root = space(root, "hierarchy-root-"+suffix[:8], "inherit")
	hidden = space(root, "hierarchy-hidden-"+suffix[:8], "closed")
	_, err := pool.Exec(ctx, `INSERT INTO post(id,content_kind)
	 SELECT create_entity_with_profile('post',CASE WHEN n%10=0 THEN $2::uuid ELSE $1::uuid END,NULL,'Hierarchy post '||n,p_created_by=>$3::uuid),'text'
	 FROM generate_series(1,690) n`, root, hidden, owner)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO room(id,kind)
	 SELECT create_entity_with_profile('room',p.id,NULL,'Hierarchy room',p_created_by=>$3::uuid),'comments'
	 FROM (SELECT e.id FROM entity e WHERE e.parent_id IN ($1,$2) AND e.entity_type='post' ORDER BY e.id) p`, root, hidden, owner)
	require.NoError(t, err)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var post uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
	 VALUES(create_entity_with_profile('post',$1,NULL,'Visible draft',p_created_by=>$2),'text') RETURNING id`, hidden, viewer).Scan(&post); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='draft_filter'`, post); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO room(id,kind)
	 VALUES(create_entity_with_profile('room',$1,NULL,'Visible draft',p_created_by=>$2),'comments')`, post, owner)
		return err
	}))

	store, trace := matrixTracedStore(t, pool)
	// The previous implementation's answer: the whole projected subtree, its collapsed children and their breadth-first order.
	bound := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
	nodes, err := store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: viewer, RootID: &root})
	require.NoError(t, err)
	all := make([]uuid.UUID, len(nodes))
	for i, n := range nodes {
		all[i] = n.ID
	}
	states := app.ProjectedRoomStates(nodes, all)
	want := []uuid.UUID{root}
	for i := 0; i < len(want); i++ {
		want = append(want, states[want[i]].Children...)
	}
	require.Len(t, want, 1+621+1, "the root, its readable rooms and the collapsed room; never the hidden subspace or its rooms")

	ids := matrixclient.MatrixIDs{Server: "hierarchy.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop()}
	hierarchy := &app.NativeHierarchyService{Tree: store, Projection: &app.NativeProjectionService{Repository: store},
		Membership: &app.NativeMembershipService{Repository: store}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.HierarchyRoutes(hierarchy)(r) })
	type wireRoom struct {
		ID       string `json:"room_id"`
		Children []struct {
			StateKey string `json:"state_key"`
		} `json:"children_state"`
	}
	page := func(limit int, from string) ([]wireRoom, string, map[string][]int64) {
		t.Helper()
		trace.take()
		path := fmt.Sprintf("/v1/rooms/%s/hierarchy?limit=%d", url.PathEscape(ids.Room(root)), limit)
		if from != "" {
			path += "&from=" + url.QueryEscape(from)
		}
		body := matrixActorRequest(t, router, viewer, http.MethodGet, path, "")
		var rooms []wireRoom
		require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
		var next string
		if raw, ok := body["next_batch"]; ok {
			require.NoError(t, json.Unmarshal(raw, &next))
		}
		return rooms, next, trace.take()
	}
	walk := func(limit int) ([]wireRoom, []int, []map[string][]int64) {
		t.Helper()
		var rooms []wireRoom
		var sizes []int
		var reads []map[string][]int64
		for from := ""; ; {
			got, next, read := page(limit, from)
			rooms, sizes, reads = append(rooms, got...), append(sizes, len(got)), append(reads, read)
			if next == "" {
				return rooms, sizes, reads
			}
			require.Less(t, len(sizes), 30, "paging ends")
			from = next
		}
	}

	rooms, sizes, reads := walk(50)
	require.Len(t, rooms, len(want), "paging by 50 serves every room once")
	for i, room := range rooms {
		require.Equal(t, ids.Room(want[i]), room.ID, "position %d follows the previous implementation's order", i)
		children := make([]string, len(room.Children))
		for j, child := range room.Children {
			children[j] = child.StateKey
		}
		wantChildren := make([]string, len(states[want[i]].Children))
		for j, child := range states[want[i]].Children {
			wantChildren[j] = ids.Room(child)
		}
		require.Equal(t, wantChildren, children, "children_state of position %d", i)
	}
	require.Equal(t, 50, sizes[0])
	// The first page holds the root, whose children_state names every child: all 691 rooms below it are read once and
	// the page is served from them. Every later page is rooms alone and reads about its own 51 (one says more follow):
	// a span of 51 holding unreadable rooms is followed by one of 102, never the 691.
	require.Equal(t, []int64{691}, reads[0]["NativeHierarchyRooms"])
	require.Equal(t, []int64{50}, reads[0]["NativeProjectedNodes"])
	for i, read := range reads[1:] {
		evaluated := int64(0)
		for _, rows := range read["NativeHierarchyRooms"] {
			evaluated += rows
		}
		require.LessOrEqual(t, evaluated, int64(4*51), "page %d evaluates about its own rooms", i+2)
		require.Equal(t, []int64{int64(sizes[i+1])}, read["NativeProjectedNodes"], "page %d summarizes its own rooms", i+2)
	}

	// A limit above the maximum serves 500 and a continuation; paging by 500 reaches every room once.
	rooms, sizes, _ = walk(1000)
	require.Equal(t, []int{500, len(want) - 500}, sizes)
	seen := map[string]bool{}
	for _, room := range rooms {
		require.False(t, seen[room.ID], "a room is served once")
		seen[room.ID] = true
	}
	require.Len(t, seen, len(want))

	// The hidden subspace stays hidden as a root.
	w := httptest.NewRecorder()
	hiddenCtx := matrixclient.WithSession(bound, matrixclient.Session{ActorID: viewer})
	router.ServeHTTP(w, httptest.NewRequestWithContext(hiddenCtx, http.MethodGet,
		"/_matrix/client/v1/rooms/"+url.PathEscape(ids.Room(hidden))+"/hierarchy", nil))
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

// A sliding list window reads names, heroes and the other room details for the rooms inside its ranges only; the list's
// count is over every eligible room (alkem-io/server-go#237). The viewer has 600 group and 20 direct conversations and
// names 30 rooms it cannot read whose activity interleaves with them: they take no slot and no count.
func TestSlidingListWindowReadsOnlyItsRoomsOverMatrix(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	suffix := uuid.NewString()
	var viewer, owner, system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Window','Viewer','Window viewer')->>'user_id')::uuid,
	 (create_user_graph(NULL,$2,'Window','Owner','Window owner')->>'user_id')::uuid,
	 (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		"window-viewer-"+suffix+"@example.test", "window-owner-"+suffix+"@example.test").Scan(&viewer, &owner, &system))
	var eligible, unreadable []uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, viewer.String()); err != nil {
			return err
		}
		// n 1..600 are the viewer's groups, 601..620 its direct rooms and 621..650 the owner's groups the viewer only names.
		var peers []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,'window-peer-'||n||'-'||$1||'@example.test','Window',
	 'Peer '||n,'Window peer '||n)->>'user_id')::uuid ORDER BY n) FROM generate_series(1,20) n`, suffix).Scan(&peers); err != nil {
			return err
		}
		var rooms []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT array_agg(id ORDER BY n) FROM (
	  SELECT g.n,create_entity_with_profile('room',(SELECT id FROM entity WHERE entity_type='messaging'),NULL,
	   CASE WHEN g.n NOT BETWEEN 601 AND 620 THEN 'Window group '||g.n END,NULL,p_created_by=>CASE WHEN g.n>620 THEN $2::uuid ELSE $1::uuid END,
	   p_detail=>jsonb_build_object('kind',CASE WHEN g.n BETWEEN 601 AND 620 THEN 'direct' ELSE 'group' END,
	    'pair_key',CASE WHEN g.n BETWEEN 601 AND 620 THEN conversation_pair($1::uuid,($3::uuid[])[g.n-600]) END)) AS id
	  FROM generate_series(1,650) g(n)) r`, viewer, owner, peers).Scan(&rooms); err != nil {
			return err
		}
		eligible, unreadable = rooms[:620], rooms[620:]
		if _, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by)
	 SELECT $1::uuid,id,'admin'::authz_credential_role,$1::uuid FROM unnest($3::uuid[]) id
	 UNION ALL SELECT $2::uuid,id,'admin',$2::uuid FROM unnest($4::uuid[]) id
	 UNION ALL SELECT p,r,'admin',$1::uuid FROM unnest($5::uuid[],$6::uuid[]) d(p,r)`,
			viewer, owner, eligible, unreadable, peers, eligible[600:]); err != nil {
			return err
		}
		// Activity: the eligible rooms at even timestamps, the unreadable ones at odd timestamps between them.
		_, err := tx.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
	 SELECT r.id,r.ts,t.id,$3,'{"body":"Message","refs":{"actors":[],"subjects":[]}}'::jsonb
	 FROM (SELECT id,1000+2*n AS ts FROM unnest($1::uuid[]) WITH ORDINALITY e(id,n)
	  UNION ALL SELECT id,1000+2*(20*n)+1 FROM unnest($2::uuid[]) WITH ORDINALITY u(id,n)) r
	 CROSS JOIN (SELECT id FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text') t`,
			eligible, unreadable, owner)
		return err
	}))
	require.Len(t, eligible, 620)
	order := slices.Clone(eligible)
	slices.Reverse(order) // newest first: the eligible rooms' activity rises with n

	store, trace := matrixTracedStore(t, pool)
	ids := matrixclient.MatrixIDs{Server: "window.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(),
		MaxRequestBytes: 1 << 20, RoomTags: store, Preferences: store, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.Sliding(r, store, nil, nil) })
	named := make([]string, len(unreadable))
	for i, id := range unreadable {
		named[i] = ids.Room(id)
	}
	namedJSON, err := json.Marshal(named)
	require.NoError(t, err)
	type wireList struct {
		Count int
		Ops   []struct {
			Range   [2]int
			RoomIDs []string `json:"room_ids"`
		}
	}
	window := func(conn, ranges string) (wireList, int, map[string][]int64) {
		t.Helper()
		trace.take()
		body := matrixActorRequest(t, router, viewer, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
			fmt.Sprintf(`{"conn_id":%q,"lists":{"all":{"ranges":%s,"timeline_limit":1}},"io.alkemio.rooms":%s}`, conn, ranges, namedJSON))
		var lists map[string]wireList
		require.NoError(t, json.Unmarshal(body["lists"], &lists))
		var rooms map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
		return lists["all"], len(rooms), trace.take()
	}
	wireOrder := func(from, to int) []string {
		out := make([]string, 0, to-from)
		for _, id := range order[from:min(to, len(order))] {
			out = append(out, ids.Room(id))
		}
		return out
	}

	list, served, read := window("first-50", "[[0,49]]")
	require.Equal(t, 620, list.Count, "the count is every eligible room; a named room the viewer cannot read is not one")
	require.Len(t, list.Ops, 1)
	require.Equal(t, wireOrder(0, 50), list.Ops[0].RoomIDs, "newest first; the unreadable rooms between them take no slot")
	require.Equal(t, 50, served)
	require.Equal(t, []int64{620}, read["NativeSyncListRooms"], "eligibility, activity and kind of every candidate, for the count")
	require.Equal(t, []int64{50}, read["NativeProjectedNodes"], "names and avatars for the window only")
	require.Equal(t, []int64{50}, read["NativeSyncConversationRooms"], "heroes and summaries for the window only")

	list, served, read = window("by-500", "[[0,499],[500,999]]")
	require.Equal(t, 620, list.Count)
	require.Len(t, list.Ops, 2)
	require.Equal(t, wireOrder(0, 500), list.Ops[0].RoomIDs)
	require.Equal(t, wireOrder(500, 1000), list.Ops[1].RoomIDs, "a window past the end is served to the end")
	seen := map[string]bool{}
	for _, op := range list.Ops {
		for _, id := range op.RoomIDs {
			require.False(t, seen[id], "a room is served once")
			seen[id] = true
		}
	}
	require.Len(t, seen, 620)
	require.Equal(t, 620, served)
	require.Equal(t, []int64{620}, read["NativeProjectedNodes"])
	for _, id := range unreadable {
		require.False(t, seen[ids.Room(id)])
	}
}
