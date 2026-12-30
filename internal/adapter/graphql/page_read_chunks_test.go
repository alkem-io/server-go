package graphql_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// chunkTrace keeps each statement's last SQL and arguments, so a test can EXPLAIN ANALYZE it as the request ran it.
type chunkTrace struct {
	postgres.SQLTracer
	mu   sync.Mutex
	last map[string]pgx.TraceQueryStartData
}

func (c *chunkTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.last[pgscope.StatementName(data.SQL)] = data
	c.mu.Unlock()
	return c.SQLTracer.TraceQueryStart(ctx, conn, data)
}

// chunkServer serves GraphQL over a registered store on a traced pool of the fixture's database.
func chunkServer(t *testing.T, pool *pgxpool.Pool, services func(*postgres.Store, *app.SubtreeService) *app.Services) (http.Handler, *chunkTrace) {
	t.Helper()
	trace := &chunkTrace{last: map[string]pgx.TraceQueryStartData{}}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	cfg.AfterConnect = pgscope.PrepareConnection
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: services(store, reader)}}), true, false), trace
}

type chunkPlan struct {
	Kind      string      `json:"Node Type"`
	Function  string      `json:"Function Name"`
	Rows      float64     `json:"Actual Rows"`
	Discarded float64     `json:"Rows Removed by Filter"`
	Loops     float64     `json:"Actual Loops"`
	Plans     []chunkPlan `json:"Plans"`
}

// rows counts what the function returned, the rows its scan's filter removed included. Both are per-loop averages and
// EXPLAIN rounds the removed rows to a whole number, so a count over several loops can be up to one higher per two loops.
func (p chunkPlan) rows(function string) int {
	n := 0
	if p.Kind == "Function Scan" && p.Function == function {
		n = int(math.Round((p.Rows + p.Discarded) * p.Loops))
	}
	for _, child := range p.Plans {
		n += child.rows(function)
	}
	return n
}

// decided re-runs the statement's last execution under EXPLAIN ANALYZE as the actor and sums the rows the function
// returned over all its calls: one per demand (or file) the statement decided.
func (c *chunkTrace) decided(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, statement, function string) int {
	t.Helper()
	c.mu.Lock()
	data, ran := c.last[statement]
	c.mu.Unlock()
	require.True(t, ran, statement)
	tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(t.Context())) }()
	require.NoError(t, pgscope.SetActorContext(t.Context(), tx, app.ActingIdentity{Requester: actor, Effective: actor}))
	var plan []struct{ Plan chunkPlan }
	require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+data.SQL, data.Args...).Scan(&plan))
	return plan[0].Plan.rows(function)
}

type chunkPage struct {
	TotalCount *int
	Edges      []struct{ Node struct{ ID uuid.UUID } }
	PageInfo   struct {
		HasNextPage bool
		EndCursor   *string
	}
}

func (p chunkPage) ids() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(p.Edges))
	for _, edge := range p.Edges {
		ids = append(ids, edge.Node.ID)
	}
	return ids
}

// assertChunkedPages checks a list's page reads against its expected order: first 50 serves the first 50 rows; first 1000
// serves the page maximum of 500 with a next page; paging by 500 reaches every row once.
func assertChunkedPages(t *testing.T, expected []uuid.UUID, ask func(first int, after *string) chunkPage) {
	t.Helper()
	page := ask(50, nil)
	require.Equal(t, expected[:50], page.ids())
	require.True(t, page.PageInfo.HasNextPage)
	page = ask(1000, nil)
	require.Len(t, page.Edges, 500, "first 1000 is served as the page maximum")
	require.True(t, page.PageInfo.HasNextPage)
	require.NotNil(t, page.PageInfo.EndCursor)
	var walked []uuid.UUID
	for after := (*string)(nil); ; after = page.PageInfo.EndCursor {
		require.Less(t, len(walked), len(expected)+1, "paging by 500 ends")
		page = ask(500, after)
		walked = append(walked, page.ids()...)
		if !page.PageInfo.HasNextPage {
			break
		}
		require.Len(t, page.Edges, 500)
	}
	require.Equal(t, expected, walked, "paging by 500 reaches every row once, in order")
}

// orderedIDs reads a list's expected order straight from the tables.
func orderedIDs(t *testing.T, pool *pgxpool.Pool, query string, args ...any) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(id) FROM (`+query+`) x`, args...).Scan(&ids))
	return ids
}

// A page decides about a page's worth of candidates: a first span of first+1, then 2x, 4x... (public #237).
const chunkBound = 4 * (50 + 1)

// spaceEvents(first: 50) over 900 events decides a page's worth of READ verdicts, not every event after the cursor; events
// the member may not read never take a slot (public #237).
func TestSpaceEventsDecideOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	var trace *chunkTrace
	f.handler, trace = chunkServer(t, f.pool, func(store *postgres.Store, reader *app.SubtreeService) *app.Services {
		return &app.Services{Boot: &app.BootService{Repository: store, Reader: reader}, Subtree: reader, SpaceEvents: &app.SpaceEvents{Repo: store, Reader: reader}}
	})
	// 600 events in the space the member reads; every third minute one in a closed child it may not read rolls up
	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,starts_at,timezone,roll_up,published_by)
	 SELECT create_entity_with_profile('post',CASE WHEN n%3=0 THEN $2::uuid ELSE $1::uuid END,NULL,'Chunk event '||n,NULL,NULL,$3),'event',
	  timestamptz '2031-01-01 00:00Z'+n*interval '1 minute','UTC',true,$3 FROM generate_series(1,900) n`, f.space, f.second, f.admin)
	require.NoError(t, err)
	const events = `SELECT p.id FROM post p JOIN entity e ON e.id=p.id WHERE e.parent_id=ANY($1) AND p.content_kind='event' ORDER BY p.starts_at,p.id`
	ask := func(first int, after *string) chunkPage {
		r := f.do(t, f.member, `query($space:UUID!,$first:Int,$after:String){spaceEvents(space:$space,first:$first,after:$after){
		 edges{node{id}} pageInfo{hasNextPage endCursor}}}`, map[string]any{"space": f.space, "first": first, "after": after})
		require.Empty(t, r.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(r.Data["spaceEvents"], &page))
		return page
	}
	assertChunkedPages(t, orderedIDs(t, f.pool, events, []uuid.UUID{f.space}), ask)
	ask(50, nil)
	interleaved := trace.decided(t, f.pool, f.member, "ReadSpaceEventWindow", "authz_evaluate")
	t.Logf("spaceEvents first 50 over 600 readable and 300 unreadable events: %d READ demands", interleaved)
	require.LessOrEqual(t, interleaved, chunkBound+1, "the page's spans and the space's own READ")

	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, f.second)
	require.NoError(t, err)
	require.Equal(t, orderedIDs(t, f.pool, events, []uuid.UUID{f.space, f.second})[:50], ask(50, nil).ids())
	readable := trace.decided(t, f.pool, f.member, "ReadSpaceEventWindow", "authz_evaluate")
	t.Logf("spaceEvents first 50 over 900 readable events: %d READ demands", readable)
	require.Equal(t, 50+1+1, readable, "one span of first+1 and the space's own READ")
}

// myTasks(first: 50) over 900 assigned tasks decides a page's worth of READ verdicts; a task on a board the viewer may not
// read never takes a slot (public #237).
func TestMyTasksDecideOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	var trace *chunkTrace
	f.handler, trace = chunkServer(t, f.pool, func(store *postgres.Store, reader *app.SubtreeService) *app.Services {
		return &app.Services{Boot: &app.BootService{Repository: store, Reader: reader}, Subtree: reader, MyTasks: &app.MyTasks{Repo: store, Reader: reader}}
	})
	board := func(space uuid.UUID) (id, assignee uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,response_kind,published_by)
		 VALUES(create_entity_with_profile('post',$1,NULL,'Chunk board',NULL,NULL,$2),'task_board','task',$2) RETURNING id`, space, f.admin).Scan(&id))
		require.NoError(t, f.pool.QueryRow(t.Context(), `WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
		 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='assignee' RETURNING id)
		 INSERT INTO choice(choice_set_id,value,created_by) SELECT id,'assigned',$2 FROM s RETURNING id`, id, f.admin).Scan(&assignee))
		return id, assignee
	}
	open, openAssignee := board(f.space)
	closed, closedAssignee := board(f.second)
	// 600 tasks on the space's board; every third minute one on the closed child's board, each assigned to the member
	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,due_at,published_by)
	 SELECT create_entity_with_profile('post',CASE WHEN n%3=0 THEN $2::uuid ELSE $1::uuid END,NULL,'Chunk task '||n,NULL,NULL,$3),'task',
	  timestamptz '2031-01-01 00:00Z'+n*interval '1 minute',$3 FROM generate_series(1,900) n`, open, closed, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO label(entity_id,value_id,actor_id)
	 SELECT p.id,CASE e.parent_id WHEN $1 THEN $3::uuid ELSE $4::uuid END,$5 FROM post p JOIN entity e ON e.id=p.id
	 WHERE e.parent_id IN ($1,$2) AND p.content_kind='task'`, open, closed, openAssignee, closedAssignee, f.member)
	require.NoError(t, err)
	const tasks = `SELECT p.id FROM post p JOIN entity e ON e.id=p.id WHERE e.parent_id=ANY($1) AND p.content_kind='task' ORDER BY p.due_at,p.id`
	ask := func(first int, after *string) chunkPage {
		r := f.do(t, f.member, `query($first:Int,$after:String){myTasks(first:$first,after:$after){edges{node{id}} pageInfo{hasNextPage endCursor}}}`,
			map[string]any{"first": first, "after": after})
		require.Empty(t, r.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(r.Data["myTasks"], &page))
		return page
	}
	assertChunkedPages(t, orderedIDs(t, f.pool, tasks, []uuid.UUID{open}), ask)
	ask(50, nil)
	interleaved := trace.decided(t, f.pool, f.member, "ReadMyTasks", "authz_evaluate")
	t.Logf("myTasks first 50 over 600 readable and 300 unreadable tasks: %d READ demands", interleaved)
	require.LessOrEqual(t, interleaved, chunkBound)

	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, f.second)
	require.NoError(t, err)
	require.Equal(t, orderedIDs(t, f.pool, tasks, []uuid.UUID{open, closed})[:50], ask(50, nil).ids())
	readable := trace.decided(t, f.pool, f.member, "ReadMyTasks", "authz_evaluate")
	t.Logf("myTasks first 50 over 900 readable tasks: %d READ demands", readable)
	require.Equal(t, 50+1, readable, "one span of first+1")
}

// files(first: 50) over 900 files decides a page's worth of file verdicts, and every file only when totalCount is
// selected; a file the member may not read never takes a slot (public #237).
func TestStorageFilesDecideOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	var trace *chunkTrace
	f.handler, trace = chunkServer(t, f.pool, func(store *postgres.Store, reader *app.SubtreeService) *app.Services {
		return &app.Services{Boot: &app.BootService{Repository: store, Reader: reader}, Subtree: reader, FileStorage: &app.FileStorageService{Repository: store}}
	})
	// 600 uploads of the member, which it reads as their creator; every third minute one of the admin, never attached
	_, err := f.pool.Exec(t.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed)
	  VALUES(sha256(gen_random_uuid()::text::bytea),gen_random_uuid()::text,4,true) RETURNING content_hash)
	 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,created_at,content_metadata)
	 SELECT entity_bucket($1),b.content_hash,'image/png',4,'chunk-'||n||'.png',CASE WHEN n%3=0 THEN $2::uuid ELSE $3::uuid END,
	  timestamptz '2031-01-01 00:00Z'+n*interval '1 minute','{"format":"png","format_version":1}' FROM b,generate_series(1,900) n`, f.space, f.admin, f.member)
	require.NoError(t, err)
	const files = `SELECT id FROM file WHERE bucket_id=entity_bucket($1) AND created_by=ANY($2) ORDER BY created_at,id`
	read := func(actor uuid.UUID, total bool, first int, after *string) chunkPage {
		document := `query($resource:UUID!,$first:Int,$after:String){files(resource:$resource,first:$first,after:$after){
		 edges{node{id}} pageInfo{hasNextPage endCursor}}}`
		if total {
			document = `query($resource:UUID!,$first:Int,$after:String){files(resource:$resource,first:$first,after:$after){totalCount
			 edges{node{id}} pageInfo{hasNextPage endCursor}}}`
		}
		r := f.do(t, actor, document, map[string]any{"resource": f.space, "first": first, "after": after})
		require.Empty(t, r.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(r.Data["files"], &page))
		return page
	}
	own := orderedIDs(t, f.pool, files, f.space, []uuid.UUID{f.member})
	assertChunkedPages(t, own, func(first int, after *string) chunkPage { return read(f.member, false, first, after) })
	read(f.member, false, 50, nil)
	interleaved := trace.decided(t, f.pool, f.member, "StorageFiles", "file_access_set")
	t.Logf("files first 50 over 600 readable and 300 unreadable files: %d file verdicts", interleaved)
	require.LessOrEqual(t, interleaved, chunkBound)
	counted := read(f.member, true, 50, nil)
	require.Equal(t, own[:50], counted.ids())
	require.Equal(t, 600, *counted.TotalCount)
	require.Equal(t, 900, trace.decided(t, f.pool, f.member, "StorageFiles", "file_access_set"), "a selected total decides every file once")

	all := orderedIDs(t, f.pool, files, f.space, []uuid.UUID{f.member, f.admin})
	require.Equal(t, all[:50], read(f.admin, false, 50, nil).ids(), "the space's administrator lists every file")
	readable := trace.decided(t, f.pool, f.admin, "StorageFiles", "file_access_set")
	t.Logf("files first 50 over 900 listed files: %d file verdicts", readable)
	require.Equal(t, 50+1, readable, "one span of first+1")
	next := read(f.admin, true, 50, read(f.admin, false, 50, nil).PageInfo.EndCursor)
	require.Equal(t, all[50:100], next.ids())
	require.Equal(t, 900, *next.TotalCount, "the total counts the files before the cursor too")
}

// library(INNOVATION_PACK, first: 50) over 600 packs and library(TEMPLATE, first: 50) over 600 templates decide a page's
// worth of READ verdicts, and every candidate only when totalCount is selected (public #237).
func TestLibraryDecidesOnlyItsPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var trace *chunkTrace
	f.handler, trace = chunkServer(t, f.pool, func(store *postgres.Store, reader *app.SubtreeService) *app.Services {
		return &app.Services{Boot: &app.BootService{Repository: store, Reader: reader}, Subtree: reader}
	})
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), statement, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO innovation_pack(id,listed,discovery_scope) SELECT create_entity_with_profile('innovation_pack',$1,
	 'chunk-pack-'||n||'-'||left(gen_random_uuid()::text,8),'Chunk pack '||n,NULL,NULL,$2),true,'public' FROM generate_series(1,600) n`,
		f.account, f.owner.Requester)
	exec(`INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,
	 'chunk-tpl-'||n||'-'||left(gen_random_uuid()::text,8),'Chunk template '||n,NULL,NULL,$2),'post' FROM generate_series(1,600) n`,
		f.listed, f.owner.Requester)
	exec(`UPDATE entity e SET created_at=timestamptz '2031-01-01 00:00Z'+substring(p.display_name FROM '[0-9]+$')::int*interval '1 minute'
	 FROM profile p WHERE p.entity_id=e.id AND p.display_name ~ '^Chunk (pack|template) [0-9]+$'`)
	for _, list := range []struct {
		name, itemType, expected string
		candidates               int
	}{
		{"packs", "INNOVATION_PACK", `SELECT e.id FROM entity e JOIN innovation_pack p ON p.id=e.id WHERE p.listed AND p.discovery_scope='public'
		 ORDER BY e.created_at DESC,e.id DESC`, 601},
		{"templates", "TEMPLATE", `SELECT e.id FROM entity e JOIN template t ON t.id=e.id JOIN innovation_pack p ON p.id=e.parent_id
		 WHERE p.listed AND p.discovery_scope='public' ORDER BY e.created_at DESC,e.id DESC`, 601},
	} {
		t.Run(list.name, func(t *testing.T) {
			read := func(total bool, first int, after *string) chunkPage {
				document := `query($type:LibraryItemType!,$first:Int,$after:String){library(filter:{itemType:$type},first:$first,after:$after){
				 edges{node{id}} pageInfo{hasNextPage endCursor}}}`
				if total {
					document = `query($type:LibraryItemType!,$first:Int,$after:String){library(filter:{itemType:$type},first:$first,after:$after){
					 totalCount edges{node{id}} pageInfo{hasNextPage endCursor}}}`
				}
				r := f.request(t, f.stranger, document, map[string]any{"type": list.itemType, "first": first, "after": after})
				require.Empty(t, r.Errors, "%+v", r.Errors)
				var page chunkPage
				require.NoError(t, json.Unmarshal(r.Data["library"], &page))
				return page
			}
			statement := map[string]string{"INNOVATION_PACK": "ReadLibraryCatalogue", "TEMPLATE": "ReadTemplates"}[list.itemType]
			expected := orderedIDs(t, f.pool, list.expected)
			require.Len(t, expected, list.candidates, "the fixture's listed pack (template) and the 600")
			assertChunkedPages(t, expected, func(first int, after *string) chunkPage { return read(false, first, after) })
			read(false, 50, nil)
			paged := trace.decided(t, f.pool, f.stranger.Requester, statement, "authz_evaluate")
			t.Logf("library %s first 50 over %d readable candidates: %d READ demands", list.name, len(expected), paged)
			require.Equal(t, 50+1, paged, "one span of first+1")
			counted := read(true, 50, read(false, 50, nil).PageInfo.EndCursor)
			require.Equal(t, expected[50:100], counted.ids())
			require.Equal(t, len(expected), *counted.TotalCount, "the total counts the candidates before the cursor too")
			require.Equal(t, len(expected), trace.decided(t, f.pool, f.stranger.Requester, statement, "authz_evaluate"),
				"a selected total decides every candidate once")
		})
	}
}
