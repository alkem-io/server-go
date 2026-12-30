package graphql_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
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

// chunkTrace keeps each statement's SQL and arguments since the last reset, so a test can EXPLAIN ANALYZE every run of it as
// the request ran it.
type chunkTrace struct {
	postgres.SQLTracer
	mu   sync.Mutex
	runs map[string][]pgx.TraceQueryStartData
}

func (c *chunkTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	name := pgscope.StatementName(data.SQL)
	c.runs[name] = append(c.runs[name], data)
	c.mu.Unlock()
	return c.SQLTracer.TraceQueryStart(ctx, conn, data)
}

// reset forgets the runs so far: the next request's are the ones measured.
func (c *chunkTrace) reset() {
	c.mu.Lock()
	c.runs = map[string][]pgx.TraceQueryStartData{}
	c.mu.Unlock()
}

// count is how often the statement ran since the last reset.
func (c *chunkTrace) count(statement string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.runs[statement])
}

// chunkServer serves GraphQL over a registered store on a traced pool of the fixture's database.
func chunkServer(t *testing.T, pool *pgxpool.Pool, services func(*postgres.Store, *app.SubtreeService) *app.Services) (http.Handler, *chunkTrace) {
	t.Helper()
	trace := &chunkTrace{runs: map[string][]pgx.TraceQueryStartData{}}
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
	Index     string      `json:"Index Name"`
	Relation  string      `json:"Relation Name"`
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

// scanned is what the plan read through the indexes the pattern names: the rows its scans returned and their filters
// removed (rounded as rows is), and the most loops one of those scans ran.
func (p chunkPlan) scanned(index string) (rows, loops int) {
	if p.Index != "" && regexp.MustCompile("^(?:"+index+")$").MatchString(p.Index) {
		rows, loops = int(math.Round((p.Rows+p.Discarded)*p.Loops)), int(p.Loops)
	}
	for _, child := range p.Plans {
		r, l := child.scanned(index)
		rows, loops = rows+r, max(loops, l)
	}
	return rows, loops
}

// read is what the plan's scans of one table returned and their filters removed, through any index.
func (p chunkPlan) read(relation string) int {
	n := 0
	if p.Relation == relation {
		n = int(math.Round((p.Rows + p.Discarded) * p.Loops))
	}
	for _, child := range p.Plans {
		n += child.read(relation)
	}
	return n
}

// uses reports whether the plan reads through an index the pattern names.
func (p chunkPlan) uses(index string) bool {
	if p.Index != "" && regexp.MustCompile("^(?:"+index+")$").MatchString(p.Index) {
		return true
	}
	for _, child := range p.Plans {
		if child.uses(index) {
			return true
		}
	}
	return false
}

// generic is the statement's generic plan, the kind the server's pools run (plan_cache_mode=force_generic_plan); without
// seqscan it is made with sequential scans disabled as the plan guard makes it: on a fixture's small tables a whole read
// can cost less, so that check is that the statement can walk its index; the EXPLAIN ANALYZE replays bound the rows it reads.
func (c *chunkTrace) generic(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, statement string, seqscan bool) chunkPlan {
	t.Helper()
	c.mu.Lock()
	runs := c.runs[statement]
	c.mu.Unlock()
	require.NotEmpty(t, runs, statement)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	results, err := conn.Conn().PgConn().Exec(t.Context(), "BEGIN; SELECT set_config('app.actor','"+actor.String()+"',true),set_config('app.requester','"+
		actor.String()+"',true); SET LOCAL plan_cache_mode=force_generic_plan; SET LOCAL enable_seqscan="+strconv.FormatBool(seqscan)+"; EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+
		runs[0].SQL+"; ROLLBACK").ReadAll()
	require.NoError(t, err)
	require.Len(t, results, 6)
	var plan []struct{ Plan chunkPlan }
	require.NoError(t, json.Unmarshal(results[4].Rows[0][0], &plan))
	return plan[0].Plan
}

// plans re-runs every run of the statement since the last reset under EXPLAIN ANALYZE as the actor, in run order.
func (c *chunkTrace) plans(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, statement string) []chunkPlan {
	t.Helper()
	c.mu.Lock()
	runs := c.runs[statement]
	c.mu.Unlock()
	require.NotEmpty(t, runs, statement)
	tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(t.Context())) }()
	require.NoError(t, pgscope.SetActorContext(t.Context(), tx, app.ActingIdentity{Requester: actor, Effective: actor}))
	plans := make([]chunkPlan, len(runs))
	for i, data := range runs {
		var plan []struct{ Plan chunkPlan }
		require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+data.SQL, data.Args...).Scan(&plan))
		plans[i] = plan[0].Plan
	}
	return plans
}

// decided sums the rows the function returned over every call in the statement's runs since the last reset: one per demand
// (or file) the request decided.
func (c *chunkTrace) decided(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, statement, function string) int {
	t.Helper()
	n := 0
	for _, plan := range c.plans(t, pool, actor, statement) {
		n += plan.rows(function)
	}
	return n
}

// sourceRead checks a page's rounds against their spans: round i reads at most (first+1)<<i rows through the list's source
// index (the fixtures keep every row of the list behind one key), each of its scans running loops times, one per key of
// the list's scope; it answers the rows read over all rounds.
func sourceRead(t *testing.T, plans []chunkPlan, index string, first, loops int) int {
	t.Helper()
	read := 0
	for i, plan := range plans {
		rows, scans := plan.scanned(index)
		require.LessOrEqual(t, rows, (first+1)<<i, "round %d reads at most its span through %s", i, index)
		require.Equal(t, loops, scans, "round %d probes %s once per key", i, index)
		read += rows
	}
	return read
}

type chunkEdge struct {
	Cursor string
	Node   struct{ ID uuid.UUID }
}

type chunkPage struct {
	TotalCount *int
	Edges      []chunkEdge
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
// the member may not read never take a slot. The window's events are the calendar's own keyed set (its spaces' posts), read
// once, as many rows for a late page as for the first (public #237).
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
		 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`, map[string]any{"space": f.space, "first": first, "after": after})
		require.Empty(t, r.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(r.Data["spaceEvents"], &page))
		return page
	}
	// measure is one page's READ demands and the entity rows it read: the calendar's child spaces and their posts
	measure := func(after *string) (demands, keyed int) {
		trace.reset()
		ask(50, after)
		plans := trace.plans(t, f.pool, f.member, "ReadSpaceEventWindow")
		require.Len(t, plans, 1, "one statement")
		return plans[0].rows("authz_evaluate"), plans[0].read("entity")
	}
	assertChunkedPages(t, orderedIDs(t, f.pool, events, []uuid.UUID{f.space}), ask)
	late := ask(500, nil).PageInfo.EndCursor
	interleaved, keyed := measure(nil)
	t.Logf("spaceEvents first 50 over 600 readable and 300 unreadable events: %d READ demands; keyed set %d entity rows", interleaved, keyed)
	require.LessOrEqual(t, interleaved, chunkBound+1, "the page's spans and the space's own READ")
	require.Equal(t, 3+900, keyed, "the three child spaces and their 900 posts, read once")
	lateDemands, lateKeyed := measure(late)
	t.Logf("spaceEvents 50 after the 500th: %d READ demands; keyed set %d entity rows", lateDemands, lateKeyed)
	require.LessOrEqual(t, lateDemands, chunkBound+1)
	require.Equal(t, keyed, lateKeyed, "the keyed set costs a late page what it costs the first")
	// a tail of events in the closed child only, after every readable one: paging serves every readable event once
	_, err = f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,starts_at,timezone,roll_up,published_by)
	 SELECT create_entity_with_profile('post',$1,NULL,'Tail event '||n,NULL,NULL,$2),'event',
	  timestamptz '2032-01-01 00:00Z'+n*interval '1 minute','UTC',true,$2 FROM generate_series(1,5) n`, f.second, f.admin)
	require.NoError(t, err)
	assertServedCursors(t, orderedIDs(t, f.pool, events, []uuid.UUID{f.space}), []int{7, 50, 333}, ask)

	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, f.second)
	require.NoError(t, err)
	all := orderedIDs(t, f.pool, events, []uuid.UUID{f.space, f.second})
	require.Equal(t, all[:50], ask(50, nil).ids())
	readable, _ := measure(nil)
	t.Logf("spaceEvents first 50 over 900 readable events: %d READ demands", readable)
	require.Equal(t, 50+1+1, readable, "one span of first+1 and the space's own READ")
	late = ask(500, nil).PageInfo.EndCursor
	trace.reset()
	require.Equal(t, all[500:550], ask(50, late).ids())
	require.Equal(t, 50+1+1, trace.decided(t, f.pool, f.member, "ReadSpaceEventWindow", "authz_evaluate"), "a late page decides one span too")
}

// myTasks(first: 50) over 900 assigned tasks decides a page's worth of READ verdicts; a task on a board the viewer may not
// read never takes a slot. The tasks are the viewer's own keyed set (its own labels), read once, as many rows for a late page
// as for the first (public #237).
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
		r := f.do(t, f.member, `query($first:Int,$after:String){myTasks(first:$first,after:$after){edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`,
			map[string]any{"first": first, "after": after})
		require.Empty(t, r.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(r.Data["myTasks"], &page))
		return page
	}
	measure := func(after *string) (demands, keyed, loops int) {
		trace.reset()
		ask(50, after)
		plans := trace.plans(t, f.pool, f.member, "ReadMyTasks")
		require.Len(t, plans, 1, "one statement")
		keyed, loops = plans[0].scanned("idx_label_actor")
		return plans[0].rows("authz_evaluate"), keyed, loops
	}
	assertChunkedPages(t, orderedIDs(t, f.pool, tasks, []uuid.UUID{open}), ask)
	late := ask(500, nil).PageInfo.EndCursor
	interleaved, keyed, loops := measure(nil)
	t.Logf("myTasks first 50 over 600 readable and 300 unreadable tasks: %d READ demands; own labels %d rows in %d loops", interleaved, keyed, loops)
	require.LessOrEqual(t, interleaved, chunkBound)
	require.Equal(t, 900, keyed, "the viewer's own labels, read once")
	require.Equal(t, 1, loops)
	lateDemands, lateKeyed, _ := measure(late)
	t.Logf("myTasks 50 after the 500th: %d READ demands; own labels %d rows", lateDemands, lateKeyed)
	require.LessOrEqual(t, lateDemands, chunkBound)
	require.Equal(t, keyed, lateKeyed, "the keyed set costs a late page what it costs the first")
	// a tail of tasks on the closed child's board only, due after every readable one: paging serves every readable task once
	_, err = f.pool.Exec(t.Context(), `WITH t AS (INSERT INTO post(id,content_kind,due_at,published_by)
	 SELECT create_entity_with_profile('post',$1,NULL,'Tail task '||n,NULL,NULL,$2),'task',timestamptz '2032-01-01 00:00Z'+n*interval '1 minute',$2
	 FROM generate_series(1,5) n RETURNING id) INSERT INTO label(entity_id,value_id,actor_id) SELECT id,$3,$4 FROM t`, closed, f.admin, closedAssignee, f.member)
	require.NoError(t, err)
	assertServedCursors(t, orderedIDs(t, f.pool, tasks, []uuid.UUID{open}), []int{7, 50, 333}, ask)

	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, f.second)
	require.NoError(t, err)
	all := orderedIDs(t, f.pool, tasks, []uuid.UUID{open, closed})
	require.Equal(t, all[:50], ask(50, nil).ids())
	readable, _, _ := measure(nil)
	t.Logf("myTasks first 50 over 900 readable tasks: %d READ demands", readable)
	require.Equal(t, 50+1, readable, "one span of first+1")
	late = ask(500, nil).PageInfo.EndCursor
	trace.reset()
	require.Equal(t, all[500:550], ask(50, late).ids())
	require.Equal(t, 50+1, trace.decided(t, f.pool, f.member, "ReadMyTasks", "authz_evaluate"), "a late page decides one span too")
}

// files(first: 50) over 900 files reads each round's span from each bucket of the scope through idx_file_bucket and decides
// a file verdict for those files only, a late page as cheaply as the first; every file is decided only by the scope read of
// a selected totalCount; a file the member may not read never takes a slot (public #237).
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
	// as many uploads in each subspace's bucket, outside the scope, interleaved in time: a bucket holds a share of the files
	_, err = f.pool.Exec(t.Context(), `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,created_at,content_metadata)
	 SELECT entity_bucket(s),f.content_hash,f.mime,f.size,f.name,f.created_by,f.created_at,f.content_metadata
	 FROM unnest($2::uuid[]) s,file f WHERE f.bucket_id=entity_bucket($1)`, f.space, []uuid.UUID{f.first, f.second, f.third})
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `VACUUM ANALYZE file`) // the state autovacuum keeps after such an insert
	require.NoError(t, err)
	var buckets int // the space's buckets without its subspaces: the space's own and its rooms'
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH RECURSIVE s AS (SELECT $1::uuid AS id UNION ALL
	 SELECT c.id FROM s JOIN entity c ON c.parent_id=s.id AND c.id<>c.parent_id AND c.entity_type<>'space')
	 SELECT count(*) FROM s JOIN storage_bucket b ON b.entity_id=s.id`, f.space).Scan(&buckets))
	require.Greater(t, buckets, 1)
	const files = `SELECT id FROM file WHERE bucket_id=entity_bucket($1) AND created_by=ANY($2) ORDER BY created_at,id`
	read := func(actor uuid.UUID, total bool, first int, after *string) chunkPage {
		document := `query($resource:UUID!,$first:Int,$after:String){files(resource:$resource,first:$first,after:$after){
		 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
		if total {
			document = `query($resource:UUID!,$first:Int,$after:String){files(resource:$resource,first:$first,after:$after){totalCount
			 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
		}
		r := f.do(t, actor, document, map[string]any{"resource": f.space, "first": first, "after": after})
		require.Empty(t, r.Errors)
		var page chunkPage
		require.NoError(t, json.Unmarshal(r.Data["files"], &page))
		return page
	}
	// rounds measures one page: the file verdicts its rounds decided and the files they read through idx_file_bucket
	rounds := func(actor uuid.UUID, after *string) (page chunkPage, verdicts, source, runs int) {
		trace.reset()
		page = read(actor, false, 50, after)
		require.Zero(t, trace.decided(t, f.pool, actor, "StorageScope", "file_access_set"), "no total, no scope-wide verdict")
		plans := trace.plans(t, f.pool, actor, "StorageFilesRound")
		require.True(t, trace.generic(t, f.pool, actor, "StorageFilesRound", true).uses("idx_file_bucket"), "the generic plan walks idx_file_bucket")
		require.True(t, trace.generic(t, f.pool, actor, "StorageFilesRound", false).uses("idx_file_bucket"), "the generic plan can walk only idx_file_bucket")
		for _, plan := range plans {
			verdicts += plan.rows("file_access_set")
		}
		return page, verdicts, sourceRead(t, plans, "idx_file_bucket", 50, buckets), len(plans)
	}
	own := orderedIDs(t, f.pool, files, f.space, []uuid.UUID{f.member})
	assertChunkedPages(t, own, func(first int, after *string) chunkPage { return read(f.member, false, first, after) })
	page, interleaved, source, runs := rounds(f.member, nil)
	require.Equal(t, own[:50], page.ids())
	t.Logf("files first 50 over 600 readable and 300 unreadable files: %d rounds, %d file verdicts, %d files read through idx_file_bucket in %d loops each",
		runs, interleaved, source, buckets)
	require.LessOrEqual(t, interleaved, chunkBound)
	require.LessOrEqual(t, source, chunkBound)
	page, lateVerdicts, lateSource, lateRuns := rounds(f.member, read(f.member, false, 350, nil).PageInfo.EndCursor)
	require.Equal(t, own[350:400], page.ids(), "the member's 350th file stands about 525 files in")
	t.Logf("files 50 after the member's 350th: %d rounds, %d file verdicts, %d files read", lateRuns, lateVerdicts, lateSource)
	require.LessOrEqual(t, lateSource, chunkBound)

	all := orderedIDs(t, f.pool, files, f.space, []uuid.UUID{f.member, f.admin})
	page, readable, source, runs := rounds(f.admin, nil)
	require.Equal(t, all[:50], page.ids(), "the space's administrator lists every file")
	t.Logf("files first 50 over 900 listed files: %d rounds, %d file verdicts, %d files read", runs, readable, source)
	require.Equal(t, []int{1, 50 + 1, 50 + 1}, []int{runs, readable, source}, "one round: a span of first+1, read and decided")
	page, readable, source, runs = rounds(f.admin, read(f.admin, false, 500, nil).PageInfo.EndCursor)
	require.Equal(t, all[500:550], page.ids())
	t.Logf("files 50 after the 500th: %d rounds, %d file verdicts, %d files read", runs, readable, source)
	require.Equal(t, []int{1, 50 + 1, 50 + 1}, []int{runs, readable, source}, "a late page costs what the first does")

	trace.reset()
	counted := read(f.member, true, 50, nil)
	require.Equal(t, own[:50], counted.ids())
	require.Equal(t, 600, *counted.TotalCount)
	require.Equal(t, 900, trace.decided(t, f.pool, f.member, "StorageScope", "file_access_set"), "a selected total decides every file once")
	next := read(f.admin, true, 50, read(f.admin, false, 50, nil).PageInfo.EndCursor)
	require.Equal(t, all[50:100], next.ids())
	require.Equal(t, 900, *next.TotalCount, "the total counts the files before the cursor too")

	// a tail of the admin's uploads only, after every file of the member: paging serves every file the member lists once
	_, err = f.pool.Exec(t.Context(), `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,created_at,content_metadata)
	 SELECT entity_bucket($1),f.content_hash,f.mime,f.size,'tail-'||n||'.png',$2,timestamptz '2032-01-01 00:00Z'+n*interval '1 minute',f.content_metadata
	 FROM (SELECT * FROM file WHERE bucket_id=entity_bucket($1) LIMIT 1) f,generate_series(1,5) n`, f.space, f.admin)
	require.NoError(t, err)
	assertServedCursors(t, own, []int{7, 50, 333}, func(first int, after *string) chunkPage { return read(f.member, false, first, after) })
	require.Equal(t, len(own), *read(f.member, true, 7, nil).TotalCount, "the total is the walk's length")
}

// library(INNOVATION_PACK, first: 50) over 900 packs and library(TEMPLATE, kinds: [POST], first: 50) over 900 templates read
// each round's span from their source index and decide those rows only, a late page as cheaply as the first; an unlisted
// pack or a template of another kind never takes a slot; every candidate is decided only by a selected totalCount
// (public #237).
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
	// every third pack unlisted, every third template a document template
	exec(`INSERT INTO innovation_pack(id,listed,discovery_scope) SELECT create_entity_with_profile('innovation_pack',$1,
	 'chunk-pack-'||n||'-'||left(gen_random_uuid()::text,8),'Chunk pack '||n,NULL,NULL,$2),n%3<>0,'public' FROM generate_series(1,900) n`,
		f.account, f.owner.Requester)
	exec(`INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,
	 'chunk-tpl-'||n||'-'||left(gen_random_uuid()::text,8),'Chunk template '||n,NULL,NULL,$2),(CASE WHEN n%3=0 THEN 'document' ELSE 'post' END)::authz_entity_kind
	 FROM generate_series(1,900) n`, f.listed, f.owner.Requester)
	exec(`UPDATE entity e SET created_at=timestamptz '2031-01-01 00:00Z'+substring(p.display_name FROM '[0-9]+$')::int*interval '1 minute'
	 FROM profile p WHERE p.entity_id=e.id AND p.display_name ~ '^Chunk (pack|template) [0-9]+$'`)
	// the state autovacuum keeps after such an insert
	exec(`VACUUM ANALYZE entity, innovation_pack, template, entity_fact`)
	var parents int // the public library's parents: its listed public packs
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM innovation_pack WHERE listed AND discovery_scope='public'`).Scan(&parents))
	for _, list := range []struct {
		name, itemType, expected, statement, index string
		kinds                                      []string
		candidates, loops                          int
	}{
		{"packs", "INNOVATION_PACK", `SELECT e.id FROM entity e JOIN innovation_pack p ON p.id=e.id WHERE p.listed AND p.discovery_scope='public'
		 ORDER BY e.created_at DESC,e.id DESC`, "ReadLibraryCatalogue", "idx_entity_catalogue_created|idx_entity_actor_created", nil, 601, 1},
		{"templates", "TEMPLATE", `SELECT e.id FROM entity e JOIN template t ON t.id=e.id JOIN innovation_pack p ON p.id=e.parent_id
		 WHERE p.listed AND p.discovery_scope='public' AND t.kind='post' ORDER BY e.created_at DESC,e.id DESC`, "ReadTemplates",
			"idx_entity_library_child_created", []string{"POST"}, 600, parents},
	} {
		t.Run(list.name, func(t *testing.T) {
			read := func(total bool, first int, after *string) chunkPage {
				filter, counted := "itemType:$type", ""
				if list.kinds != nil { // a pack list takes no kinds
					filter = "itemType:$type,kinds:[" + strings.Join(list.kinds, ",") + "]"
				}
				if total {
					counted = "totalCount"
				}
				document := `query($type:LibraryItemType!,$first:Int,$after:String){library(filter:{` + filter + `},first:$first,after:$after){
				 ` + counted + ` edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
				r := f.request(t, f.stranger, document, map[string]any{"type": list.itemType, "first": first, "after": after})
				require.Empty(t, r.Errors, "%+v", r.Errors)
				var page chunkPage
				require.NoError(t, json.Unmarshal(r.Data["library"], &page))
				return page
			}
			// rounds measures one page without a total: its READ demands and the rows its rounds read from the source index
			rounds := func(after *string) (page chunkPage, demands, source, runs int) {
				trace.reset()
				page = read(false, 50, after)
				require.Zero(t, trace.count("ReadLibraryCatalogueTotal"), "no total, no count")
				plans := trace.plans(t, f.pool, f.stranger.Requester, list.statement)
				require.True(t, trace.generic(t, f.pool, f.stranger.Requester, list.statement, false).uses(list.index), "the generic plan walks %s", list.index)
				for _, plan := range plans {
					demands += plan.rows("authz_evaluate")
					promoted, loops := plan.scanned("idx_entity_fact_promoted") // the promoted part and the rest's promote probe
					require.Zero(t, promoted, "no pack is promoted")
					require.LessOrEqual(t, loops, 1, "each read of the promoted set runs once")
				}
				return page, demands, sourceRead(t, plans, list.index, 50, list.loops), len(plans)
			}
			expected := orderedIDs(t, f.pool, list.expected)
			require.Len(t, expected, list.candidates, "the 600 and, for packs, the fixture's listed pack")
			assertChunkedPages(t, expected, func(first int, after *string) chunkPage { return read(false, first, after) })
			page, demands, source, runs := rounds(nil)
			require.Equal(t, expected[:50], page.ids())
			t.Logf("library %s first 50 over 900 rows, a third of them no candidate: %d rounds, %d READ demands, %d rows read through %s in %d loops",
				list.name, runs, demands, source, list.index, list.loops)
			require.LessOrEqual(t, demands, chunkBound)
			require.LessOrEqual(t, source, chunkBound)
			page, demands, source, runs = rounds(read(false, 350, nil).PageInfo.EndCursor)
			require.Equal(t, expected[350:400], page.ids(), "the 350th candidate stands about 525 rows in")
			t.Logf("library %s 50 after the 350th: %d rounds, %d READ demands, %d rows read", list.name, runs, demands, source)
			require.LessOrEqual(t, demands, chunkBound)
			require.LessOrEqual(t, source, chunkBound)

			trace.reset()
			counted := read(true, 50, read(false, 50, nil).PageInfo.EndCursor)
			require.Equal(t, expected[50:100], counted.ids())
			require.Equal(t, len(expected), *counted.TotalCount, "the total counts the candidates before the cursor too")
			total := map[string]string{"INNOVATION_PACK": "ReadLibraryCatalogueTotal", "TEMPLATE": "ReadTemplates"}[list.itemType]
			plans := trace.plans(t, f.pool, f.stranger.Requester, total)
			require.Equal(t, len(expected), plans[len(plans)-1].rows("authz_evaluate"), "a selected total decides every candidate once, in its own statement")

			// a tail of hidden rows only, older than every candidate, besides the hidden ones between them; for packs, promoted
			// ones too, one of them unlisted: paging serves every candidate once, from the last row served
			if list.kinds == nil {
				exec(`INSERT INTO innovation_pack(id,listed,discovery_scope) SELECT create_entity_with_profile('innovation_pack',$1,
				 'tail-pack-'||n||'-'||left(gen_random_uuid()::text,8),'Tail pack '||n,NULL,NULL,$2),false,'public' FROM generate_series(1,5) n`,
					f.account, f.owner.Requester)
				exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
				 SELECT e.id,'innovation_pack','promote',ROW('boolean',true,NULL,NULL)::authz_scalar FROM entity e JOIN profile p ON p.entity_id=e.id
				 WHERE p.display_name IN ('Chunk pack 3','Chunk pack 100','Chunk pack 451','Chunk pack 899')
				 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`)
				list.expected = `SELECT e.id FROM entity e JOIN innovation_pack p ON p.id=e.id
				 LEFT JOIN entity_fact f ON f.entity_id=e.id AND f.fact_id='promote' AND (f.value).boolean_value
				 WHERE p.listed AND p.discovery_scope='public' ORDER BY f.entity_id IS NULL,e.created_at DESC,e.id DESC`
			} else {
				exec(`INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,
				 'tail-tpl-'||n||'-'||left(gen_random_uuid()::text,8),'Tail template '||n,NULL,NULL,$2),'document' FROM generate_series(1,5) n`,
					f.listed, f.owner.Requester)
			}
			exec(`UPDATE entity e SET created_at=timestamptz '2000-01-01 00:00Z'+substring(p.display_name FROM '[0-9]+$')::int*interval '1 minute'
			 FROM profile p WHERE p.entity_id=e.id AND p.display_name ~ '^Tail (pack|template) [0-9]+$'`)
			expected = orderedIDs(t, f.pool, list.expected)
			require.Len(t, expected, list.candidates)
			assertServedCursors(t, expected, []int{7, 50, 333}, func(first int, after *string) chunkPage { return read(false, first, after) })
			require.Equal(t, len(expected), *read(true, 7, nil).TotalCount, "the total is the walk's length")
		})
	}

	// a scope the caller may not READ lists nothing: none of its templates is read or decided, so none leaves the statement
	exec(`INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES($1,'subspace_default',$2)`, f.privateRoot, f.spaceTemplate)
	trace.reset()
	refused := f.request(t, f.owner, pickerDefaults, map[string]any{"root": f.privateRoot})
	require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code)
	plans := trace.plans(t, f.pool, f.owner.Requester, "ReadTemplates")
	require.Len(t, plans, 1)
	require.Equal(t, 2, plans[0].rows("authz_evaluate"), "the scope's own READ and READ_META, no template's READ")
}
