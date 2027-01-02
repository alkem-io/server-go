package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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

// matrixFixture is the shared setup of the Matrix page tests: a database of its own with a viewer, an owner and the
// service actor, and a store over it with the declared registry and the native roster, whose statements' arguments
// the trace records.
type matrixFixture struct {
	pool                  *pgxpool.Pool
	store                 *postgres.Store
	trace                 *matrixArgsTrace
	ids                   matrixclient.MatrixIDs
	viewer, owner, system uuid.UUID
	suffix                string
}

// matrixArgsTrace records the arguments of each statement the store runs, by statement name.
type matrixArgsTrace struct {
	postgres.SQLTracer
	mu   sync.Mutex
	args map[string][][]any
}

func (m *matrixArgsTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	m.mu.Lock()
	m.args[pgscope.StatementName(data.SQL)] = append(m.args[pgscope.StatementName(data.SQL)], data.Args)
	m.mu.Unlock()
	return m.SQLTracer.TraceQueryStart(ctx, conn, data)
}

// ids returns the uuid list argument at position arg of each run of the named statement since the last reset.
func (m *matrixArgsTrace) ids(name string, arg int) [][]uuid.UUID {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]uuid.UUID, 0, len(m.args[name]))
	for _, args := range m.args[name] {
		ids, _ := args[arg].([]uuid.UUID)
		out = append(out, ids)
	}
	return out
}

func (m *matrixArgsTrace) reset() {
	m.mu.Lock()
	m.args = map[string][][]any{}
	m.mu.Unlock()
}

func newMatrixFixture(t *testing.T, label string) matrixFixture {
	t.Helper()
	f := matrixFixture{pool: testkit.RegistryDatabase(t), suffix: uuid.NewString()[:8]}
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_user_graph(NULL,$1,$3,'Viewer',$3||' viewer')->>'user_id')::uuid,
	 (create_user_graph(NULL,$2,$3,'Owner',$3||' owner')->>'user_id')::uuid,
	 (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		label+"-viewer-"+f.suffix+"@example.test", label+"-owner-"+f.suffix+"@example.test", label).Scan(&f.viewer, &f.owner, &f.system))
	f.trace = &matrixArgsTrace{args: map[string][][]any{}}
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = f.trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	source := pgscope.New(traced)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	f.store, f.ids = store.WithNativeRoster(postgres.ReadNativeRosterHolders), matrixclient.MatrixIDs{Server: "page.test", System: f.system}
	return f
}

// router mounts the hierarchy and sliding sync routes over the fixture's store; membership is the fresh verdict the
// hierarchy narrows its rows by.
func (f matrixFixture) router(t *testing.T, membership app.NativeMembershipRepository) http.Handler {
	t.Helper()
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: f.ids}, Tokens: tokens, Logger: zap.NewNop(),
		MaxRequestBytes: 1 << 20, RoomTags: f.store, Preferences: f.store, Deliveries: f.store}
	hierarchy := &app.NativeHierarchyService{Tree: f.store, Projection: &app.NativeProjectionService{Repository: f.store}, Membership: membership}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		routes.HierarchyRoutes(hierarchy)(r)
		routes.Sliding(r, f.store, nil, nil)
	})
	return router
}

// space creates a space below parent (an account-held top-level space below the platform) with the parent rights policy.
func (f matrixFixture) space(t *testing.T, parent uuid.UUID, handle, policy string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,$3,
	 jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,'subspace_invites',false,
	 'parent_rights_policy',$4::text,'allow_platform_support_as_admin',false,'visibility','active'),
	 CASE WHEN $1=platform_id() THEN (SELECT e.id FROM entity e WHERE e.parent_id=$5 AND e.entity_type='account') END,$5)`,
		parent, handle+"-"+f.suffix, "Page "+policy, policy, f.owner).Scan(&id))
	return id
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

// matrixHierarchyPage reads one hierarchy page over Matrix: its room ids, each room's children_state keys and
// next_batch ("" for none).
func matrixHierarchyPage(t *testing.T, router http.Handler, viewer uuid.UUID, root string, limit int, from string) ([]string, map[string][]string, string) {
	t.Helper()
	path := fmt.Sprintf("/v1/rooms/%s/hierarchy?limit=%d", url.PathEscape(root), limit)
	if from != "" {
		path += "&from=" + url.QueryEscape(from)
	}
	body := matrixActorRequest(t, router, viewer, http.MethodGet, path, "")
	var rooms []struct {
		ID       string `json:"room_id"`
		Children []struct {
			StateKey string `json:"state_key"`
		} `json:"children_state"`
	}
	require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
	ids, children := make([]string, len(rooms)), make(map[string][]string, len(rooms))
	for i, room := range rooms {
		ids[i] = room.ID
		for _, child := range room.Children {
			children[room.ID] = append(children[room.ID], child.StateKey)
		}
	}
	var next string
	if raw, ok := body["next_batch"]; ok {
		require.NoError(t, json.Unmarshal(raw, &next))
	}
	return ids, children, next
}

// walkHierarchy pages through order (the hierarchy's breadth-first order; gone holds the rooms the viewer left) by limit
// and checks every page: it is the next limit rooms after the last room served that the viewer still has, a page
// followed by another is full, and next_batch is sent exactly while such a room follows, so a tail of left rooms ends
// the walk. With bringBack, the left rooms right after the last room served come back between pages: since next_batch is
// opaque, the next page starting with them is what shows next_batch is that room, not a later room read and dropped.
func walkHierarchy(t *testing.T, page func(from string) ([]string, string), order []uuid.UUID, gone map[uuid.UUID]bool,
	limit int, name func(uuid.UUID) string, bringBack bool,
) {
	t.Helper()
	last := -1 // the position in order of the last room served
	for from, pages := "", 0; ; pages++ {
		require.Less(t, pages, 40, "limit %d: paging ends", limit)
		var want []string
		next := last + 1
		for ; next < len(order) && len(want) < limit; next++ {
			if !gone[order[next]] {
				want = append(want, name(order[next]))
			}
		}
		more := slices.ContainsFunc(order[next:], func(id uuid.UUID) bool { return !gone[id] })
		got, token := page(from)
		require.Equal(t, want, got, "limit %d: the page after position %d starts right after the last room served", limit, last)
		if token == "" {
			require.False(t, more, "limit %d: a next_batch while a room follows", limit)
			return
		}
		require.True(t, more, "limit %d: no next_batch after the last room served, never a phantom page", limit)
		last = slices.IndexFunc(order, func(id uuid.UUID) bool { return name(id) == got[len(got)-1] })
		gap := last + 1
		for gap < len(order) && gone[order[gap]] {
			gap++
		}
		if bringBack && gap < len(order) { // a gap before the next room the viewer has, not the tail
			for _, id := range order[last+1 : gap] {
				delete(gone, id)
			}
		}
		from = token
	}
}

// The hierarchy pages follow the previous implementation's answer, the breadth-first order of the whole projected
// subtree with every row's children_state (alkem-io/server-go#237). The root holds 621 readable discussion rooms,
// interleaved with 69 rooms under a subspace the viewer cannot read, and one readable room below that subspace that
// collapses to the root. A limit above the maximum serves 500 and a continuation.
func TestHierarchyPagesFollowTheProjectionOverMatrix(t *testing.T) {
	t.Parallel()
	f := newMatrixFixture(t, "hierarchy")
	ctx := t.Context()
	var platform uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	root := f.space(t, platform, "hierarchy-root", "inherit")
	hidden := f.space(t, root, "hierarchy-hidden", "closed")
	_, err := f.pool.Exec(ctx, `INSERT INTO post(id,content_kind)
	 SELECT create_entity_with_profile('post',CASE WHEN n%10=0 THEN $2::uuid ELSE $1::uuid END,NULL,'Hierarchy post '||n,p_created_by=>$3::uuid),'text'
	 FROM generate_series(1,690) n`, root, hidden, f.owner)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO room(id,kind)
	 SELECT create_entity_with_profile('room',p.id,NULL,'Hierarchy room',p_created_by=>$3::uuid),'comments'
	 FROM (SELECT e.id FROM entity e WHERE e.parent_id IN ($1,$2) AND e.entity_type='post' ORDER BY e.id) p`, root, hidden, f.owner)
	require.NoError(t, err)
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		var post uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
	 VALUES(create_entity_with_profile('post',$1,NULL,'Visible draft',p_created_by=>$2),'text') RETURNING id`, hidden, f.viewer).Scan(&post); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'draft')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='draft_filter'`, post); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO room(id,kind)
	 VALUES(create_entity_with_profile('room',$1,NULL,'Visible draft',p_created_by=>$2),'comments')`, post, f.owner)
		return err
	}))

	// The previous implementation's answer: the whole projected subtree, its collapsed children and their breadth-first order.
	bound := app.WithActor(ctx, app.ActorContext{Requester: f.viewer, Effective: f.viewer})
	nodes, err := f.store.ProjectedNodes(bound, app.ProjectionQuery{ActorID: f.viewer, RootID: &root})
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

	router := f.router(t, &app.NativeMembershipService{Repository: f.store})
	children := map[string][]string{}
	page := func(limit int) func(string) ([]string, string) {
		return func(from string) ([]string, string) {
			ids, kids, next := matrixHierarchyPage(t, router, f.viewer, f.ids.Room(root), limit, from)
			maps.Copy(children, kids)
			return ids, next
		}
	}
	walkHierarchy(t, page(50), want, nil, 50, f.ids.Room, false)
	for _, id := range want {
		wantChildren := make([]string, len(states[id].Children))
		for j, child := range states[id].Children {
			wantChildren[j] = f.ids.Room(child)
		}
		require.Equal(t, wantChildren, append([]string{}, children[f.ids.Room(id)]...), "children_state of %s", id)
	}
	walkHierarchy(t, page(1000), want, nil, 500, f.ids.Room, false) // the maximum: a page of 500 and a continuation

	// The hidden subspace stays hidden as a root.
	w := httptest.NewRecorder()
	hiddenCtx := matrixclient.WithSession(bound, matrixclient.Session{ActorID: f.viewer})
	router.ServeHTTP(w, httptest.NewRequestWithContext(hiddenCtx, http.MethodGet,
		"/_matrix/client/v1/rooms/"+url.PathEscape(f.ids.Room(hidden))+"/hierarchy", nil))
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

// leftSince is the fresh membership verdict after the viewer left some rooms since the projection read them: the
// hierarchy's order and the projection see them, its later membership read no longer does. Real content rooms diverge
// only by such a race, so the test moves the later read alone.
type leftSince struct {
	read app.NativeMembershipRepository
	gone map[uuid.UUID]bool
}

func (l leftSince) Memberships(ctx context.Context, q app.RoomMembershipQuery) ([]app.RoomMembership, error) {
	rows, err := l.read.Memberships(ctx, q)
	for i := range rows {
		rows[i].Joined = rows[i].Joined && !l.gone[rows[i].RoomID]
	}
	return rows, err
}

// A room left since the order read gives up its slot over Matrix (alkem-io/server-go#237): the page refills from the
// order, next_batch is the last room served, a page of left rooms reads on to the next room served, and a tail of left
// rooms ends the hierarchy with no next_batch. The root holds 30 rooms; the viewer left the 5th, the 11th to the 22nd
// and the last three. A second walk brings the left rooms right after the last room served back between pages, which
// shows next_batch is that room.
func TestHierarchyPagesSkipRoomsLeftSinceOverMatrix(t *testing.T) {
	t.Parallel()
	f := newMatrixFixture(t, "left")
	ctx := t.Context()
	var platform uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	root := f.space(t, platform, "left-root", "inherit")
	var rooms []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH p AS (
	  INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,NULL,'Left post '||n,p_created_by=>$2),'text'
	  FROM generate_series(1,30) n RETURNING id),
	 r AS (INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',p.id,NULL,'Left room',p_created_by=>$2),'comments' FROM p RETURNING id)
	 SELECT array_agg(r.id ORDER BY r.id) FROM r`, root, f.owner).Scan(&rooms)) // one transaction: one created_at, id order
	require.Len(t, rooms, 30)
	left := map[uuid.UUID]bool{rooms[4]: true, rooms[27]: true, rooms[28]: true, rooms[29]: true}
	for _, id := range rooms[10:22] {
		left[id] = true
	}
	var stillHeld []string
	for _, id := range rooms {
		if !left[id] {
			stillHeld = append(stillHeld, f.ids.Room(id))
		}
	}
	order := append([]uuid.UUID{root}, rooms...)
	for _, walk := range []struct {
		limits    []int
		bringBack bool
	}{{[]int{1, 2, 3, 5, 50}, false}, {[]int{1, 2, 3, 5}, true}} {
		for _, limit := range walk.limits {
			gone := maps.Clone(left)
			router := f.router(t, leftSince{read: &app.NativeMembershipService{Repository: f.store}, gone: gone})
			walkHierarchy(t, func(from string) ([]string, string) {
				ids, children, next := matrixHierarchyPage(t, router, f.viewer, f.ids.Room(root), limit, from)
				if from == "" && !walk.bringBack {
					require.Equal(t, stillHeld, children[f.ids.Room(root)], "the root names the rooms the viewer still has")
				}
				return ids, next
			}, order, gone, limit, f.ids.Room, walk.bringBack)
		}
	}
}

// A sliding list window is the client's range of every eligible room, newest first, with a true count, and a selected
// space's m.space.child edges name the eligible rooms below it (alkem-io/server-go#237). The viewer has 600 group and
// 20 direct conversations and names 30 rooms it cannot read whose activity interleaves with them: they take no slot and
// no count. It also names a space with two discussion rooms and a room of another space, and subscribes to the space.
func TestSlidingWindowsServeTheirRangeAndSpaceEdgesOverMatrix(t *testing.T) {
	t.Parallel()
	f := newMatrixFixture(t, "window")
	ctx := t.Context()
	var eligible, unreadable []uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, f.viewer.String()); err != nil {
			return err
		}
		// n 1..600 are the viewer's groups, 601..620 its direct rooms and 621..650 the owner's groups the viewer only names.
		var peers []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,'window-peer-'||n||'-'||$1||'@example.test','Window',
	 'Peer '||n,'Window peer '||n)->>'user_id')::uuid ORDER BY n) FROM generate_series(1,20) n`, f.suffix).Scan(&peers); err != nil {
			return err
		}
		var rooms []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT array_agg(id ORDER BY n) FROM (
	  SELECT g.n,create_entity_with_profile('room',(SELECT id FROM entity WHERE entity_type='messaging'),NULL,
	   CASE WHEN g.n NOT BETWEEN 601 AND 620 THEN 'Window group '||g.n END,NULL,p_created_by=>CASE WHEN g.n>620 THEN $2::uuid ELSE $1::uuid END,
	   p_detail=>jsonb_build_object('kind',CASE WHEN g.n BETWEEN 601 AND 620 THEN 'direct' ELSE 'group' END,
	    'pair_key',CASE WHEN g.n BETWEEN 601 AND 620 THEN conversation_pair($1::uuid,($3::uuid[])[g.n-600]) END)) AS id
	  FROM generate_series(1,650) g(n)) r`, f.viewer, f.owner, peers).Scan(&rooms); err != nil {
			return err
		}
		eligible, unreadable = rooms[:620], rooms[620:]
		if _, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by)
	 SELECT $1::uuid,id,'admin'::authz_credential_role,$1::uuid FROM unnest($3::uuid[]) id
	 UNION ALL SELECT $2::uuid,id,'admin',$2::uuid FROM unnest($4::uuid[]) id
	 UNION ALL SELECT p,r,'admin',$1::uuid FROM unnest($5::uuid[],$6::uuid[]) d(p,r)`,
			f.viewer, f.owner, eligible, unreadable, peers, eligible[600:]); err != nil {
			return err
		}
		// Activity: the eligible rooms at even timestamps, the unreadable ones at odd timestamps between them.
		_, err := tx.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
	 SELECT r.id,r.ts,t.id,$3,'{"body":"Message","refs":{"actors":[],"subjects":[]}}'::jsonb
	 FROM (SELECT id,1000+2*n AS ts FROM unnest($1::uuid[]) WITH ORDINALITY e(id,n)
	  UNION ALL SELECT id,1000+2*(20*n)+1 FROM unnest($2::uuid[]) WITH ORDINALITY u(id,n)) r
	 CROSS JOIN (SELECT id FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text') t`,
			eligible, unreadable, f.owner)
		return err
	}))
	require.Len(t, eligible, 620)
	order := slices.Clone(eligible)
	slices.Reverse(order) // newest first: the eligible rooms' activity rises with n

	router := f.router(t, &app.NativeMembershipService{Repository: f.store})
	named := make([]string, len(unreadable))
	for i, id := range unreadable {
		named[i] = f.ids.Room(id)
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
	window := func(conn, ranges string) (wireList, int) {
		t.Helper()
		body := matrixActorRequest(t, router, f.viewer, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
			fmt.Sprintf(`{"conn_id":%q,"lists":{"all":{"ranges":%s,"timeline_limit":1}},"io.alkemio.rooms":%s}`, conn, ranges, namedJSON))
		var lists map[string]wireList
		require.NoError(t, json.Unmarshal(body["lists"], &lists))
		var rooms map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
		return lists["all"], len(rooms)
	}
	wireOrder := func(from, to int) []string {
		out := make([]string, 0, to-from)
		for _, id := range order[from:min(to, len(order))] {
			out = append(out, f.ids.Room(id))
		}
		return out
	}

	f.trace.reset()
	list, served := window("first-50", "[[0,49]]")
	require.Equal(t, 620, list.Count, "the count is every eligible room; a named room the viewer cannot read is not one")
	require.Len(t, list.Ops, 1)
	require.Equal(t, wireOrder(0, 50), list.Ops[0].RoomIDs, "newest first; the unreadable rooms between them take no slot")
	require.Equal(t, 50, served)
	projected, summarized := f.trace.ids("NativeProjectedNodes", 3), f.trace.ids("NativeSyncConversationRooms", 0)
	require.Len(t, projected, 1)
	require.ElementsMatch(t, order[:50], projected[0], "names and avatars for the window's rooms alone")
	require.Len(t, summarized, 1)
	require.ElementsMatch(t, order[:50], summarized[0], "heroes and summaries for the window's rooms alone")

	list, served = window("by-500", "[[0,499],[500,999]]")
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
	for _, id := range unreadable {
		require.False(t, seen[f.ids.Room(id)])
	}

	// A subscribed space's m.space.child edges name the named rooms below it and never the other named room.
	var platform uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	room := func(parent uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `WITH p AS (INSERT INTO post(id,content_kind)
	 VALUES(create_entity_with_profile('post',$1,NULL,'Edges post',p_created_by=>$2),'text') RETURNING id)
	 INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',p.id,NULL,'Edges room',p_created_by=>$2),'comments' FROM p
	 RETURNING id`, parent, f.owner).Scan(&id))
		return id
	}
	selected, other := f.space(t, platform, "edges-selected", "inherit"), f.space(t, platform, "edges-other", "inherit")
	first, second, elsewhere := room(selected), room(selected), room(other)
	edges, err := json.Marshal([]string{f.ids.Room(selected), f.ids.Room(first), f.ids.Room(second), f.ids.Room(elsewhere)})
	require.NoError(t, err)
	f.trace.reset()
	body := matrixActorRequest(t, router, f.viewer, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
		fmt.Sprintf(`{"conn_id":"edges","room_subscriptions":{%q:{"timeline_limit":1,"required_state":[["m.space.child","*"]]}},"io.alkemio.rooms":%s}`,
			f.ids.Room(selected), edges))
	var subscribed map[string]struct {
		State []struct {
			Type     string `json:"type"`
			StateKey string `json:"state_key"`
		} `json:"required_state"`
	}
	require.NoError(t, json.Unmarshal(body["rooms"], &subscribed))
	var children []string
	for _, event := range subscribed[f.ids.Room(selected)].State {
		if event.Type == "m.space.child" {
			children = append(children, event.StateKey)
		}
	}
	require.ElementsMatch(t, []string{f.ids.Room(first), f.ids.Room(second)}, children, "the space names the named rooms below it")
	projected, summarized = f.trace.ids("NativeProjectedNodes", 3), f.trace.ids("NativeSyncConversationRooms", 0)
	require.Len(t, projected, 1)
	require.ElementsMatch(t, []uuid.UUID{selected, first, second}, projected[0], "the space and the rooms below it; never the other space's room")
	require.Equal(t, [][]uuid.UUID{{selected}}, summarized, "the selected space alone is summarized")
}
