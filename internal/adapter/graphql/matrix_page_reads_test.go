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
	"github.com/jackc/pgx/v5/pgconn"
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

// matrixPlanReads sums, per statement, what PostgreSQL's executed plans (auto_explain) read: the entity rows its scans
// returned or filtered out, times their loops; the index probes into entity; and the READ demands it evaluated.
type matrixPlanReads struct {
	mu   sync.Mutex
	read map[string]matrixPlanRead
}

type matrixPlanRead struct{ statements, entityRows, entityProbes, demands int }

type matrixPlanNode struct {
	Relation  string           `json:"Relation Name"`
	Function  string           `json:"Function Name"`
	Rows      float64          `json:"Actual Rows"`
	Loops     float64          `json:"Actual Loops"`
	Discarded float64          `json:"Rows Removed by Filter"`
	Children  []matrixPlanNode `json:"Plans"`
}

func (n matrixPlanNode) add(r *matrixPlanRead) {
	switch {
	case n.Relation == "entity":
		r.entityRows += int((n.Rows + n.Discarded) * n.Loops)
		r.entityProbes += int(n.Loops)
	case n.Function == "authz_evaluate":
		r.demands += int(n.Rows * n.Loops)
	}
	for _, kid := range n.Children {
		kid.add(r)
	}
}

func (m *matrixPlanReads) notice(_ *pgconn.PgConn, notice *pgconn.Notice) {
	header, body, ok := strings.Cut(notice.Message, "\n")
	var plan struct {
		Query string         `json:"Query Text"`
		Plan  matrixPlanNode `json:"Plan"`
	}
	if !ok || !strings.HasSuffix(header, "plan:") || json.Unmarshal([]byte(body), &plan) != nil {
		return
	}
	name := pgscope.StatementName(plan.Query)
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.read[name]
	r.statements++
	plan.Plan.add(&r)
	m.read[name] = r
}

func (m *matrixPlanReads) take() map[string]matrixPlanRead {
	m.mu.Lock()
	defer m.mu.Unlock()
	read := m.read
	m.read = map[string]matrixPlanRead{}
	return read
}

// matrixExplainedStore is a store whose connections report every executed plan to the returned reads.
func matrixExplainedStore(t *testing.T, pool *pgxpool.Pool) (*postgres.Store, *matrixPlanReads) {
	t.Helper()
	reads := &matrixPlanReads{read: map[string]matrixPlanRead{}}
	cfg := pool.Config().Copy()
	for k, v := range map[string]string{"session_preload_libraries": "auto_explain", "auto_explain.log_min_duration": "0",
		"auto_explain.log_analyze": "on", "auto_explain.log_timing": "off", "auto_explain.log_format": "json",
		"auto_explain.log_level": "notice"} {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	cfg.ConnConfig.OnNotice = reads.notice
	explained, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(explained.Close)
	source := pgscope.New(explained)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	return store.WithNativeRoster(postgres.ReadNativeRosterHolders), reads
}

// A hierarchy page over a deep and wide tree reads the spaces and rooms of the spaces whose children it serves, and the
// spaces of the levels above it that place it in the order, never the whole subtree (alkem-io/server-go#237). The root
// has 8 subspaces of 6 subspaces each; every space holds 30 discussions with a comment room (the root 40), created after
// the subspaces. The executed plans show what each page read from entity.
func TestHierarchyPageOverADeepAndWideTreeReadsItsOwnPartOverMatrix(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	suffix := uuid.NewString()[:8]
	var viewer, owner, root, system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Deep','Viewer','Deep viewer')->>'user_id')::uuid,
	 (create_user_graph(NULL,$2,'Deep','Owner','Deep owner')->>'user_id')::uuid,
	 (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		"deep-viewer-"+suffix+"@example.test", "deep-owner-"+suffix+"@example.test").Scan(&viewer, &owner, &system))
	spaces := func(parents []uuid.UUID, each int, level string) []uuid.UUID {
		t.Helper()
		var ids []uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(create_space_graph(p,'deep-'||$3||'-'||$4||'-'||o||'-'||n,'Deep space',
	 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
	 CASE WHEN p=platform_id() THEN (SELECT e.id FROM entity e WHERE e.parent_id=$5 AND e.entity_type='account') END,$5) ORDER BY o,n)
	 FROM unnest($1::uuid[]) WITH ORDINALITY u(p,o), generate_series(1,$2::int) n`, parents, each, suffix, level, owner).Scan(&ids))
		return ids
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&root))
	root = spaces([]uuid.UUID{root}, 1, "r")[0]
	level1 := spaces([]uuid.UUID{root}, 8, "a")
	level2 := spaces(level1, 6, "b")
	_, err := pool.Exec(ctx, `WITH p AS (
	  INSERT INTO post(id,content_kind)
	  SELECT create_entity_with_profile('post',s,NULL,'Deep post '||n,p_created_by=>$3::uuid),'text'::authz_entity_kind
	  FROM unnest($1::uuid[]) s, generate_series(1,30) n UNION ALL
	  SELECT create_entity_with_profile('post',$2::uuid,NULL,'Deep root post '||n,p_created_by=>$3::uuid),'text' FROM generate_series(1,40) n
	  RETURNING id)
	 INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',p.id,NULL,'Deep room',p_created_by=>$3::uuid),'comments' FROM p`,
		append(slices.Clone(level1), level2...), root, owner)
	require.NoError(t, err)
	ids := matrixclient.MatrixIDs{Server: "deep.test", System: system}
	// own: what a space's children_state reads (its posts, their rooms, its subspaces; none for a room); above: the
	// space each room or space hangs under.
	own, above := map[string]int{}, map[string]string{}
	var subtree int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity_subtree($1)`, root).Scan(&subtree))
	rows, err := pool.Query(ctx, `SELECT d.id,(SELECT count(*) FROM entity c WHERE c.parent_id=d.id)
	 +(SELECT count(*) FROM entity r JOIN entity p ON p.id=r.parent_id WHERE p.parent_id=d.id AND p.entity_type='post'),
	 COALESCE((SELECT CASE WHEN e.entity_type='post' THEN e.parent_id ELSE e.id END FROM entity e WHERE e.id=x.parent_id),d.id)
	 FROM entity_subtree($1) d JOIN entity x ON x.id=d.id WHERE d.entity_type IN ('space','room')`, root)
	require.NoError(t, err)
	for rows.Next() {
		var id, parent uuid.UUID
		var children int
		require.NoError(t, rows.Scan(&id, &children, &parent))
		own[ids.Room(id)], above[ids.Room(id)] = children, ids.Room(parent)
	}
	require.NoError(t, rows.Err())

	store, reads := matrixExplainedStore(t, pool)
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop()}
	hierarchy := &app.NativeHierarchyService{Tree: store, Projection: &app.NativeProjectionService{Repository: store},
		Membership: &app.NativeMembershipService{Repository: store}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.HierarchyRoutes(hierarchy)(r) })
	type page struct {
		rooms []string
		read  matrixPlanRead
	}
	var pages []page
	for from := ""; ; {
		reads.take()
		path := fmt.Sprintf("/v1/rooms/%s/hierarchy?limit=50", url.PathEscape(ids.Room(root)))
		if from != "" {
			path += "&from=" + url.QueryEscape(from)
		}
		body := matrixActorRequest(t, router, viewer, http.MethodGet, path, "")
		var rooms []struct {
			ID string `json:"room_id"`
		}
		require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
		p := page{}
		for _, room := range rooms {
			p.rooms = append(p.rooms, room.ID)
		}
		for name, r := range reads.take() {
			if strings.HasPrefix(name, "NativeHierarchy") {
				p.read.statements += r.statements
				p.read.entityRows += r.entityRows
				p.read.entityProbes += r.entityProbes
				p.read.demands += r.demands
			}
		}
		pages = append(pages, p)
		raw, more := body["next_batch"]
		if !more {
			break
		}
		require.NoError(t, json.Unmarshal(raw, &from))
		require.Less(t, len(pages), 100, "paging ends")
	}
	served := map[string]bool{}
	for _, p := range pages {
		for _, id := range p.rooms {
			require.False(t, served[id], "a room is served once")
			served[id] = true
		}
	}
	require.Len(t, served, 1+8+48+40+8*30+48*30, "every space and room once")
	// A page reads the root and its anchor, the spaces of the levels above it that place it (57 spaces in all), and the
	// own children of each space it serves or continues through, plus the next one when it looks for one more child.
	// It never reads the rest of the subtree: the deepest spaces' rooms are read by the pages that serve them.
	for i, p := range pages {
		touched := map[string]bool{}
		for _, id := range p.rooms {
			touched[id], touched[above[id]] = true, true
		}
		bound := 2 + 57 + 88
		for id := range touched {
			bound += own[id]
		}
		require.LessOrEqual(t, p.read.entityRows, bound, "page %d reads its own part of the tree", i+1)
		require.Less(t, p.read.entityRows, subtree/3, "page %d", i+1)
	}
	t.Logf("subtree %d entities; %d pages of 50", subtree, len(pages))
	for _, i := range []int{0, 1, len(pages) * 3 / 4, len(pages) - 1} {
		r := pages[i].read
		t.Logf("page %d: %d hierarchy statements read %d entity rows in %d index probes and evaluated %d READ demands",
			i+1, r.statements, r.entityRows, r.entityProbes, r.demands)
	}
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
	// The first page holds the root, whose children_state names every child: all 691 rooms below it are read once, the
	// 622 the viewer sees leave the statement, and the page is served from them. Every later page is rooms alone and
	// reads about its own 51 (one says more follow) in the store's rounds, each returning the rooms it read for the round
	// to keep its scan position: a span of 52 holding unreadable rooms is followed by one of 104, never the 691. A page
	// summarizes its rooms and, when one follows, that next one, which must be served for a next page.
	require.Equal(t, []int64{622}, reads[0]["NativeHierarchyRooms"])
	require.Equal(t, []int64{51}, reads[0]["NativeProjectedNodes"])
	for i, read := range reads[1:] {
		seen := int64(0)
		for _, rows := range read["NativeHierarchyRooms"] {
			seen += rows
		}
		require.LessOrEqual(t, seen, int64(4*51), "page %d reads about its own rooms", i+2)
		summarized := int64(sizes[i+1] + min(1, len(sizes)-i-2)) // and the next node, unless it is the last page
		require.Equal(t, []int64{summarized}, read["NativeProjectedNodes"], "page %d summarizes its own rooms", i+2)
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
// and the last three.
func TestHierarchyPagesSkipRoomsLeftSinceOverMatrix(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	suffix := uuid.NewString()[:8]
	var viewer, owner, root, system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Left','Viewer','Left viewer')->>'user_id')::uuid,
	 (create_user_graph(NULL,$2,'Left','Owner','Left owner')->>'user_id')::uuid,
	 (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		"left-viewer-"+suffix+"@example.test", "left-owner-"+suffix+"@example.test").Scan(&viewer, &owner, &system))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Left root',
	 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
	 (SELECT e.id FROM entity e WHERE e.parent_id=$2 AND e.entity_type='account'),$2)`, "left-root-"+suffix, owner).Scan(&root))
	var rooms []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH p AS (
	  INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,NULL,'Left post '||n,p_created_by=>$2),'text'
	  FROM generate_series(1,30) n RETURNING id),
	 r AS (INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',p.id,NULL,'Left room',p_created_by=>$2),'comments' FROM p RETURNING id)
	 SELECT array_agg(r.id ORDER BY r.id) FROM r`, root, owner).Scan(&rooms)) // one transaction: one created_at, id order
	require.Len(t, rooms, 30)
	gone := map[uuid.UUID]bool{rooms[4]: true, rooms[27]: true, rooms[28]: true, rooms[29]: true}
	for _, id := range rooms[10:22] {
		gone[id] = true
	}

	store, _ := matrixTracedStore(t, pool)
	ids := matrixclient.MatrixIDs{Server: "left.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop()}
	hierarchy := &app.NativeHierarchyService{Tree: store, Projection: &app.NativeProjectionService{Repository: store},
		Membership: leftSince{read: &app.NativeMembershipService{Repository: store}, gone: gone}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.HierarchyRoutes(hierarchy)(r) })
	want := []string{ids.Room(root)}
	var children []string
	for _, id := range rooms {
		if !gone[id] {
			want, children = append(want, ids.Room(id)), append(children, ids.Room(id))
		}
	}
	for _, limit := range []int{1, 2, 3, 5, 50} {
		var got []string
		for from, pages := "", 0; ; pages++ {
			require.Less(t, pages, 40, "limit %d: paging ends", limit)
			path := fmt.Sprintf("/v1/rooms/%s/hierarchy?limit=%d", url.PathEscape(ids.Room(root)), limit)
			if from != "" {
				path += "&from=" + url.QueryEscape(from)
			}
			body := matrixActorRequest(t, router, viewer, http.MethodGet, path, "")
			var page []struct {
				ID       string `json:"room_id"`
				Children []struct {
					StateKey string `json:"state_key"`
				} `json:"children_state"`
			}
			require.NoError(t, json.Unmarshal(body["rooms"], &page))
			require.NotEmpty(t, page, "limit %d: a next_batch is followed by a room served, never a phantom page", limit)
			for _, room := range page {
				got = append(got, room.ID)
				if room.ID == ids.Room(root) {
					stateKeys := make([]string, len(room.Children))
					for i, child := range room.Children {
						stateKeys[i] = child.StateKey
					}
					require.Equal(t, children, stateKeys, "the root names the rooms the viewer still has")
				}
			}
			raw, more := body["next_batch"]
			if !more {
				break
			}
			require.Len(t, page, limit, "limit %d: a page followed by another is full", limit)
			require.NoError(t, json.Unmarshal(raw, &from))
		}
		require.Equal(t, want, got, "limit %d: every room the viewer still has, once, in order, and no page after the last", limit)
	}

	// next_batch is the last room served, never a room the page did not return: the rooms left right after it come back
	// between pages, and the next page starts with them.
	order := append([]uuid.UUID{root}, rooms...)
	for _, limit := range []int{1, 2, 3, 5} {
		back := maps.Clone(gone)
		hierarchy := &app.NativeHierarchyService{Tree: store, Projection: &app.NativeProjectionService{Repository: store},
			Membership: leftSince{read: &app.NativeMembershipService{Repository: store}, gone: back}}
		router := chi.NewRouter()
		router.Route("/_matrix/client", func(r chi.Router) { routes.HierarchyRoutes(hierarchy)(r) })
		walkHierarchyServedCursor(t, func(from string) ([]string, string) {
			return matrixHierarchyPage(t, router, viewer, ids.Room(root), limit, from)
		}, order, back, limit, ids.Room)
	}
}

// matrixHierarchyPage reads one hierarchy page over Matrix: its room ids and next_batch ("" for none).
func matrixHierarchyPage(t *testing.T, router http.Handler, viewer uuid.UUID, root string, limit int, from string) ([]string, string) {
	t.Helper()
	path := fmt.Sprintf("/v1/rooms/%s/hierarchy?limit=%d", url.PathEscape(root), limit)
	if from != "" {
		path += "&from=" + url.QueryEscape(from)
	}
	body := matrixActorRequest(t, router, viewer, http.MethodGet, path, "")
	var rooms []struct {
		ID string `json:"room_id"`
	}
	require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
	ids := make([]string, len(rooms))
	for i, room := range rooms {
		ids[i] = room.ID
	}
	var next string
	if raw, ok := body["next_batch"]; ok {
		require.NoError(t, json.Unmarshal(raw, &next))
	}
	return ids, next
}

// walkHierarchyServedCursor pages through order (the root, then its rooms; gone holds the rooms the viewer left) by
// limit and checks each next_batch by what follows it, since the token is opaque: between pages, the left rooms right
// after the last room served come back, so the next page starts with them only when next_batch is that room, not a
// later room read and dropped. A page followed by another is full, and the tail of left rooms, which never comes back,
// ends the walk with no next_batch.
func walkHierarchyServedCursor(t *testing.T, page func(from string) ([]string, string), order []uuid.UUID, gone map[uuid.UUID]bool,
	limit int, name func(uuid.UUID) string,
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
		if gap < len(order) { // a gap before the next room the viewer has, not the tail
			for _, id := range order[last+1 : gap] {
				delete(gone, id)
			}
		}
		from = token
	}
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

// A selected space's m.space.child edges name the eligible rooms below it, so the room details project the selected
// rooms and the named rooms below a selected space, never the other named rooms (alkem-io/server-go#237). The viewer
// names a space with two discussion rooms, a room of another space, and subscribes to the first space alone.
func TestSlidingSpaceDetailsProjectOnlyTheRoomsBelowItOverMatrix(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	suffix := uuid.NewString()[:8]
	var viewer, owner, system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Edges','Viewer','Edges viewer')->>'user_id')::uuid,
	 (create_user_graph(NULL,$2,'Edges','Owner','Edges owner')->>'user_id')::uuid,
	 (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		"edges-viewer-"+suffix+"@example.test", "edges-owner-"+suffix+"@example.test").Scan(&viewer, &owner, &system))
	space := func(handle string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Edges space',
	 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
	 (SELECT e.id FROM entity e WHERE e.parent_id=$2 AND e.entity_type='account'),$2)`, handle+"-"+suffix, owner).Scan(&id))
		return id
	}
	room := func(parent uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `WITH p AS (INSERT INTO post(id,content_kind)
	 VALUES(create_entity_with_profile('post',$1,NULL,'Edges post',p_created_by=>$2),'text') RETURNING id)
	 INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',p.id,NULL,'Edges room',p_created_by=>$2),'comments' FROM p
	 RETURNING id`, parent, owner).Scan(&id))
		return id
	}
	selected, other := space("edges-selected"), space("edges-other")
	first, second, elsewhere := room(selected), room(selected), room(other)

	store, trace := matrixTracedStore(t, pool)
	ids := matrixclient.MatrixIDs{Server: "edges.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(),
		MaxRequestBytes: 1 << 20, RoomTags: store, Preferences: store, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) { routes.Sliding(r, store, nil, nil) })
	named, err := json.Marshal([]string{ids.Room(selected), ids.Room(first), ids.Room(second), ids.Room(elsewhere)})
	require.NoError(t, err)
	trace.take()
	body := matrixActorRequest(t, router, viewer, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
		fmt.Sprintf(`{"conn_id":"edges","room_subscriptions":{%q:{"timeline_limit":1,"required_state":[["m.space.child","*"]]}},"io.alkemio.rooms":%s}`,
			ids.Room(selected), named))
	read := trace.take()
	var rooms map[string]struct {
		State []struct {
			Type     string `json:"type"`
			StateKey string `json:"state_key"`
		} `json:"required_state"`
	}
	require.NoError(t, json.Unmarshal(body["rooms"], &rooms))
	var children []string
	for _, event := range rooms[ids.Room(selected)].State {
		if event.Type == "m.space.child" {
			children = append(children, event.StateKey)
		}
	}
	require.ElementsMatch(t, []string{ids.Room(first), ids.Room(second)}, children, "the space names the named rooms below it")
	require.Equal(t, []int64{2}, read["NativeSyncRoomsBelow"], "of the three other named rooms, two are below the space")
	require.Equal(t, []int64{3}, read["NativeProjectedNodes"], "the space and the rooms below it; never the other space's room")
}
