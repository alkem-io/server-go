package graphql_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// verdictTrace keeps every execution of each named statement since its last replay, to replay them under EXPLAIN ANALYZE,
// and the rows each of its executions returned.
type verdictTrace struct {
	postgres.SQLTracer
	names []string
	mu    sync.Mutex
	sent  map[string][]pgx.TraceQueryStartData
	rows  []int64
}

type verdictKey struct{}

func (v *verdictTrace) keep(sql string, args []any) bool {
	name := pgscope.StatementName(sql)
	if !slices.Contains(v.names, name) {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent[name] = append(v.sent[name], pgx.TraceQueryStartData{SQL: sql, Args: args})
	return true
}

func (v *verdictTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if v.keep(data.SQL, data.Args) {
		ctx = context.WithValue(ctx, verdictKey{}, true)
	}
	return v.SQLTracer.TraceQueryStart(ctx, conn, data)
}

func (v *verdictTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if kept, _ := ctx.Value(verdictKey{}).(bool); kept {
		v.mu.Lock()
		v.rows = append(v.rows, data.CommandTag.RowsAffected())
		v.mu.Unlock()
	}
	v.SQLTracer.TraceQueryEnd(ctx, conn, data)
}

func (v *verdictTrace) TraceBatchQuery(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	if v.keep(data.SQL, data.Args) {
		v.mu.Lock()
		v.rows = append(v.rows, data.CommandTag.RowsAffected())
		v.mu.Unlock()
	}
	v.SQLTracer.TraceBatchQuery(ctx, conn, data)
}

func (v *verdictTrace) take() []int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	rows := v.rows
	v.rows = nil
	return rows
}

// verdictPlan is an EXPLAIN (ANALYZE, FORMAT JSON) node: an authz_evaluate scan's rows are the verdicts it returned, an
// index scan's rows and the rows its filter removed are the index entries it read on each loop.
type verdictPlan struct {
	Function string        `json:"Function Name"`
	Index    string        `json:"Index Name"`
	Rows     float64       `json:"Actual Rows"`
	Removed  float64       `json:"Rows Removed by Filter"`
	Loops    float64       `json:"Actual Loops"`
	Plans    []verdictPlan `json:"Plans"`
}

func (p verdictPlan) verdicts() (sum float64) {
	if p.Function == "authz_evaluate" {
		sum = (p.Rows + p.Removed) * p.Loops
	}
	for _, child := range p.Plans {
		sum += child.verdicts()
	}
	return sum
}

// read is what the plan's scans of the named index read: the entries over every loop, and the loops.
func (p verdictPlan) read(index string) (rows, loops float64) {
	if p.Index == index {
		rows, loops = (p.Rows+p.Removed)*p.Loops, p.Loops
	}
	for _, child := range p.Plans {
		r, l := child.read(index)
		rows, loops = rows+r, loops+l
	}
	return rows, loops
}

// rounds replays the named statement's executions since the last replay as the viewer, in order, and returns their plans.
func (v *verdictTrace) rounds(t *testing.T, pool *pgxpool.Pool, viewer uuid.UUID, name string) []verdictPlan {
	t.Helper()
	ctx := t.Context()
	v.mu.Lock()
	sent := v.sent[name]
	v.sent[name] = nil
	v.mu.Unlock()
	require.NotEmpty(t, sent, "%s was executed", name)
	// a connection of its own that knows the authorization types the store's statements bind
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	require.NoError(t, pgscope.PrepareConnection(ctx, conn))
	plans := make([]verdictPlan, 0, len(sent))
	for _, round := range sent {
		var raw []byte
		require.NoError(t, pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, viewer.String()); err != nil {
				return err
			}
			return tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+round.SQL, round.Args...).Scan(&raw)
		}))
		var explained []struct{ Plan verdictPlan }
		require.NoError(t, json.Unmarshal(raw, &explained))
		plans = append(plans, explained[0].Plan)
	}
	return plans
}

// executed counts the named statement's executions since its last replay; forget drops them unreplayed.
func (v *verdictTrace) executed(name string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.sent[name])
}

func (v *verdictTrace) forget(names ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, name := range names {
		v.sent[name] = nil
	}
}

// verdicts replays the named statement's executions since the last replay as the viewer and counts the verdicts their
// evaluator calls returned: every demand the rounds decided, the page's candidates among them.
func (v *verdictTrace) verdicts(t *testing.T, pool *pgxpool.Pool, viewer uuid.UUID, name string) (sum int) {
	t.Helper()
	for _, plan := range v.rounds(t, pool, viewer, name) {
		sum += int(plan.verdicts())
	}
	return sum
}

// roundRead is one round's read of its list's source index: the entries it read over every loop, and the loops.
func roundRead(t *testing.T, plans []verdictPlan, index string) (rows, loops int) {
	t.Helper()
	require.Len(t, plans, 1, "one round")
	r, l := plans[0].read(index)
	return int(r), int(l)
}

// pageReadServer serves the membership and actor lists from a store on its own pool of the fixture's database whose named
// statements the returned trace keeps.
func pageReadServer(t *testing.T, pool *pgxpool.Pool, names ...string) (http.Handler, *verdictTrace) {
	t.Helper()
	trace := &verdictTrace{names: names, sent: map[string][]pgx.TraceQueryStartData{}}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: store, Accounts: store}, Repository: store, Domain: "platform.test"}
	guard := &app.AuthzGuard{Access: store.Credentials(), Logger: zaptest.NewLogger(t)}
	svc := &app.Services{Boot: boot, Guard: guard,
		Membership:     &app.MembershipService{Repository: store, Boot: boot, Repo: store, Guard: guard, Reader: store},
		ActorAdmin:     &app.ActorAdminService{Repo: store},
		ActorDirectory: &app.ActorDirectory{Repo: store, Reader: store, MentionRooms: store}}
	return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: svc}}), true, false), trace
}

type pageReadConnection struct {
	TotalCount *int
	Edges      []struct {
		Node struct {
			ID    uuid.UUID
			Actor struct{ ID uuid.UUID }
		}
	}
	PageInfo struct {
		HasNextPage bool
		EndCursor   *string
	}
}

// pageRead runs one list document and returns its root connection, its node (or member actor) ids and its statements.
func pageRead(t *testing.T, f *inviteFixture, viewer uuid.UUID, document, root string, variables map[string]any) (pageReadConnection, []uuid.UUID, int) {
	t.Helper()
	answer := f.do(t, viewer, document, variables)
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var data map[string]pageReadConnection
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	connection := data[root]
	ids := make([]uuid.UUID, 0, len(connection.Edges))
	for _, edge := range connection.Edges {
		id := edge.Node.ID
		if id == uuid.Nil { // a member: its actor
			id = edge.Node.Actor.ID
		}
		ids = append(ids, id)
	}
	return connection, ids, answer.Extensions.SQLQueries
}

// pageWalk pages a list by size to its end and returns every id in page order.
func pageWalk(t *testing.T, f *inviteFixture, viewer uuid.UUID, document, root string, size int, variables map[string]any) []uuid.UUID {
	t.Helper()
	var walked []uuid.UUID
	for pages := 0; ; pages++ {
		require.Less(t, pages, 20, "paging ends")
		variables["first"] = size
		connection, ids, _ := pageRead(t, f, viewer, document, root, variables)
		walked = append(walked, ids...)
		if !connection.PageInfo.HasNextPage {
			return walked
		}
		variables["after"] = *connection.PageInfo.EndCursor
	}
}

// servedPages asks pages of a list document for assertServedCursors: variables are the list's own, first and after are
// the page's (a variable after is where the walk starts).
func servedPages(t *testing.T, f *inviteFixture, viewer uuid.UUID, document, root string, variables map[string]any) func(int, *string) chunkPage {
	return func(first int, after *string) chunkPage {
		t.Helper()
		page := maps.Clone(variables)
		page["first"] = first
		if after != nil {
			page["after"] = *after
		}
		answer := f.do(t, viewer, document, page)
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data map[string]chunkPage
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		return data[root]
	}
}

// servedSizes are the page sizes the paging rule is checked at: one smaller than a round, one at the usual page, one at
// a large page.
var servedSizes = []int{7, 50, 333}

// members(first: N) reads rounds of N+1 holders and decides only those: agents the viewer may not face, interleaved by
// name, never take a slot and cost a second round; a late page costs what the first does; totalCount is counted only when
// selected, in its own statement; a request above the page maximum is served 500 and a cursor, and paging by 500 reaches
// every member once (alkem-io/server-go#237). A holder's name sits in profile, not in its credential, so each round reads
// the holders' credential keys after the cursor: the test reports those reads beside the span's.
func TestMembersReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	tag := "rows-" + uuid.NewString()[:8]
	var users []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,$1||'-'||n||'@example.test','Rows','Member',
	 $1||' '||lpad(n::text,4,'0'))->>'user_id')::uuid ORDER BY n) FROM generate_series(1,600) n`, tag).Scan(&users))
	owner, account := inviteUser(t, f.pool, "Hidden agents' owner")
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT u,$1::uuid,'member'::public.authz_credential_role FROM unnest($2::uuid[]) u
	 UNION ALL SELECT (create_agent_graph($3,NULL,$4||' '||lpad(n::text,4,'0')||' agent','generic','{}','none',p_created_by=>$5)->>'agent_id')::uuid,
	  $1::uuid,'member' FROM (SELECT generate_series(1,600,3) UNION ALL SELECT 9999) g(n)`, f.space, users, account, tag, owner)
	require.NoError(t, err)
	// isolated: this database withholds the agents' public READ_META, so the viewer may face none of them
	_, err = f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE target_type='virtual_contributor' AND privilege='READ_META'`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	handler, trace := pageReadServer(t, f.pool, "GetMembershipActors", "GetMembershipTotal")
	f.handler = handler
	const document = `query($resource:UUID!,$first:Int,$after:String,$terms:String,$actorType:String){
 members(resource:$resource,first:$first,after:$after,terms:$terms,actorType:$actorType){edges{node{actor{id}}} pageInfo{hasNextPage endCursor}}}`
	const counted = `query($resource:UUID!,$first:Int,$terms:String){members(resource:$resource,first:$first,terms:$terms){
 totalCount edges{node{actor{id}}} pageInfo{hasNextPage endCursor}}}`
	vars := func(first int, actorType any, after any) map[string]any {
		return map[string]any{"resource": f.space, "first": first, "terms": tag, "actorType": actorType, "after": after}
	}
	round := func(label string, want []uuid.UUID, variables map[string]any) []verdictPlan {
		page, ids, _ := pageRead(t, f, f.admin, document, "members", variables)
		require.Equal(t, want, ids, label)
		require.True(t, page.PageInfo.HasNextPage, label)
		plans := trace.rounds(t, f.pool, f.admin, "GetMembershipActors")
		for i, plan := range plans {
			keys, _ := plan.read("credential_holders_typed")
			t.Logf("members %s, round %d: %.0f verdicts, %.0f holder credential keys read", label, i+1, plan.verdicts(), keys)
		}
		return plans
	}

	// every candidate readable: one round, the span's faces and the resource's own question
	plans := round("first 50 of 600 users", users[:50], vars(50, "user", nil))
	require.Len(t, plans, 1)
	require.LessOrEqual(t, plans[0].verdicts(), float64(51+1), "the span's faces, not 600")
	page, _, _ := pageRead(t, f, f.admin, document, "members", vars(500, "user", nil))
	trace.forget("GetMembershipActors")
	plans = round("50 after the 500th user", users[500:550], vars(50, "user", *page.PageInfo.EndCursor))
	require.Len(t, plans, 1, "a late page is one round too")
	require.LessOrEqual(t, plans[0].verdicts(), float64(51+1), "a late page decides what the first does")

	// the agents interleaved by name are refused faces: the page is the first 50 users, a second round pays for them
	plans = round("first 50 of 800 with 200 hidden agents", users[:50], vars(50, nil, nil))
	require.Len(t, plans, 2, "the hidden agents in the first span cost a second, twice as large")
	require.LessOrEqual(t, plans[0].verdicts()+plans[1].verdicts(), float64(51+102+2))

	// totalCount only when selected, in its own statement
	_, _, plain := pageRead(t, f, f.admin, document, "members", vars(50, nil, nil))
	require.Zero(t, trace.executed("GetMembershipTotal"), "no total without totalCount")
	page, _, withTotal := pageRead(t, f, f.admin, counted, "members", vars(50, nil, nil))
	require.Equal(t, 600, *page.TotalCount, "the faceable holders, the hidden agents not counted")
	require.Equal(t, plain+1, withTotal, "a selected total is one statement of its own")
	trace.forget("GetMembershipActors")
	require.GreaterOrEqual(t, trace.verdicts(t, f.pool, f.admin, "GetMembershipTotal"), 800, "a selected total decides every holder")

	// above the maximum: 500 and a cursor; by 500 every member once, in order
	page, ids, _ := pageRead(t, f, f.admin, document, "members", vars(1000, nil, nil))
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, users, pageWalk(t, f, f.admin, document, "members", 500, vars(500, nil, nil)))
	// hidden agents between the users and after the last one ('9999 agent'): every user once, no phantom next page
	assertServedCursors(t, users, servedSizes, servedPages(t, f, f.admin, `query($resource:UUID!,$first:Int,$after:String,$terms:String){
 members(resource:$resource,first:$first,after:$after,terms:$terms){edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`, "members",
		map[string]any{"resource": f.space, "terms": tag}))
}

// requests(first: N) reads a resource's requests in rounds of N+1 from its newest-first index and decides only those; a
// late page costs what the first does; under the actor key, requests on spaces the viewer may not read never take a slot
// and cost only the next round; totalCount is counted only when selected, in its own statement; paging by 500 reaches
// every request once (alkem-io/server-go#237).
func TestRequestsReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	var invitees []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,'req-'||n||'-'||gen_random_uuid()||'@example.test',
	 'Rows','Invitee','Rows invitee '||n)->>'user_id')::uuid ORDER BY n) FROM generate_series(1,600) n`).Scan(&invitees))
	f.invite(t, f.admin, map[string]any{"actors": invitees})
	// one invitee on six spaces, newest last; the viewer administers the second, fourth and sixth only, so the oldest
	// request is a hidden tail
	invitee, _ := inviteUser(t, f.pool, "Six-space invitee")
	viewer, _ := inviteUser(t, f.pool, "Users admin of three")
	f.grant(t, viewer, entity.PlatformID, "users-admin")
	var spaceAccount uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&spaceAccount))
	readable := make([]uuid.UUID, 0, 3)
	for i := range 6 {
		var space uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Six '||$2::int,$3::jsonb,$4,$5)`,
			"six-"+uuid.NewString(), i, inviteSpaceFacts, spaceAccount, f.admin).Scan(&space))
		answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": space, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		if i%2 == 1 {
			f.grant(t, viewer, space, "admin")
			readable = append(readable, data.Invite[0].Request.ID)
		}
	}
	slices.Reverse(readable) // newest first
	analyzed(t, f.pool)
	handler, trace := pageReadServer(t, f.pool, "MembershipRequestsPage", "MembershipRequestsTotal")
	f.handler = handler
	const document = `query($resource:UUID,$actor:UUID,$first:Int,$after:String){requests(resource:$resource,actor:$actor,first:$first,after:$after){
 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
	const counted = `query($resource:UUID,$actor:UUID,$first:Int){requests(resource:$resource,actor:$actor,first:$first){
 totalCount edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`

	resource := func(first int, after any) map[string]any {
		return map[string]any{"resource": f.space, "first": first, "after": after}
	}
	round := func(label string, variables map[string]any) []uuid.UUID {
		page, ids, _ := pageRead(t, f, f.admin, document, "requests", variables)
		require.Len(t, ids, 50, label)
		require.True(t, page.PageInfo.HasNextPage, label)
		plans := trace.rounds(t, f.pool, f.admin, "MembershipRequestsPage")
		read, loops := roundRead(t, plans, "idx_entity_request_created")
		t.Logf("requests %s: 1 round, %.0f verdicts, %d requests read through idx_entity_request_created in %d loop",
			label, plans[0].verdicts(), read, loops)
		require.LessOrEqual(t, read, 2*51, label)
		require.Equal(t, 1, loops, label)
		require.LessOrEqual(t, plans[0].verdicts(), float64(1+51+1), "the key's admission, the span's requests and their one resource")
		return ids
	}
	first := round("first 50 of 600", resource(50, nil))
	page, _, _ := pageRead(t, f, f.admin, document, "requests", resource(500, nil))
	trace.forget("MembershipRequestsPage")
	late := round("50 after the 500th", resource(50, *page.PageInfo.EndCursor))
	require.NotContains(t, late, first[0])

	_, _, plain := pageRead(t, f, f.admin, document, "requests", resource(50, nil))
	require.Zero(t, trace.executed("MembershipRequestsTotal"), "no total without totalCount")
	page, _, withTotal := pageRead(t, f, f.admin, counted, "requests", map[string]any{"resource": f.space, "first": 50})
	require.Equal(t, 600, *page.TotalCount)
	require.Equal(t, plain+1, withTotal, "a selected total is one statement of its own")
	trace.forget("MembershipRequestsPage")
	require.Greater(t, trace.verdicts(t, f.pool, f.admin, "MembershipRequestsTotal"), 600, "a selected total decides every request")

	page, ids, _ := pageRead(t, f, f.admin, document, "requests", map[string]any{"resource": f.space, "first": 1000})
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	walked := pageWalk(t, f, f.admin, document, "requests", 500, map[string]any{"resource": f.space})
	require.Len(t, walked, 600)
	slices.SortFunc(walked, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	require.Len(t, slices.Compact(walked), 600, "each request once")

	// the actor key across six spaces: the unreadable ones are skipped span by span, the pages are the readable ones
	var after any
	for _, want := range readable {
		page, ids, _ = pageRead(t, f, viewer, document, "requests", map[string]any{"actor": invitee, "first": 1, "after": after})
		require.Equal(t, []uuid.UUID{want}, ids)
		after = *page.PageInfo.EndCursor
	}
	require.False(t, page.PageInfo.HasNextPage)
	page, ids, _ = pageRead(t, f, viewer, counted, "requests", map[string]any{"actor": invitee, "first": 2})
	require.Equal(t, readable[:2], ids)
	require.Equal(t, 3, *page.TotalCount, "the readable three")
	assertServedCursors(t, readable, servedSizes, servedPages(t, f, viewer, document, "requests", map[string]any{"actor": invitee}))
}

// actors(admin, canAcceptTransfer) reads rounds of N+1 users from the handle index and decides TRANSFER_RESOURCE_ACCEPT on
// those users' accounts only: a late page costs what the first does; refused accounts interleaved by handle never take a
// slot and cost a second round; totalCount is counted only when selected, in its own statement; paging by 500 reaches
// every passing actor once (alkem-io/server-go#237).
func TestAdminTransferActorsReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	tag := uuid.NewString()[:8]
	operator, _ := inviteUser(t, f.pool, "Transfer operator")
	f.grant(t, operator, entity.PlatformID, "users-admin")
	// 800 users by handle; every fourth one's account refuses the operator's transfer, the others accept it
	var accepting, refusing []uuid.UUID
	rows, err := f.pool.Query(ctx, `SELECT n,(create_user_graph('xfer-'||$1||'-'||lpad(n::text,4,'0'),'xfer-'||$1||'-'||n||'@example.test',
	 'Xfer','User','Xfer '||lpad(n::text,4,'0')||' '||$1||CASE WHEN n%4=0 THEN 'no' ELSE 'yes' END)->>'user_id')::uuid
	 FROM generate_series(1,800) n ORDER BY n`, tag)
	require.NoError(t, err)
	for rows.Next() {
		var n int
		var id uuid.UUID
		require.NoError(t, rows.Scan(&n, &id))
		if n%4 == 0 {
			refusing = append(refusing, id)
		} else {
			accepting = append(accepting, id)
		}
	}
	require.NoError(t, rows.Err())
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
	 SELECT $1,a.id,'admin' FROM entity a WHERE a.entity_type='account' AND a.parent_id=ANY($2::uuid[])`, operator, accepting)
	require.NoError(t, err)
	analyzed(t, f.pool)
	handler, trace := pageReadServer(t, f.pool, "ListActorsAdmin", "ListActorsAdminTotal")
	f.handler = handler
	const document = `query($terms:String,$accept:Boolean,$first:Int,$after:String){actors(filter:{types:["user"],terms:$terms,canAcceptTransfer:$accept},
 first:$first,after:$after){edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
	const counted = `query($terms:String,$accept:Boolean,$first:Int){actors(filter:{types:["user"],terms:$terms,canAcceptTransfer:$accept},first:$first){
 totalCount edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`

	round := func(label string, want []uuid.UUID, variables map[string]any) {
		page, ids, _ := pageRead(t, f, operator, document, "actors", variables)
		require.Equal(t, want, ids, label)
		require.True(t, page.PageInfo.HasNextPage, label)
		plans := trace.rounds(t, f.pool, operator, "ListActorsAdmin")
		for i, plan := range plans {
			read, loops := plan.read("idx_entity_actor_handle")
			span := 51 << i
			t.Logf("admin transfer %s, round %d of %d: %.0f verdicts (admission, the span's accounts, the window's READ_USER_PII), "+
				"%.0f users read through idx_entity_actor_handle in %.0f loop", label, i+1, len(plans), plan.verdicts(), read, loops)
			require.LessOrEqual(t, read, float64(span), label)
			require.Equal(t, float64(1), loops, label)
			require.LessOrEqual(t, plan.verdicts(), float64(1+span+51), "admission, the span's accounts and the window, not 600")
		}
		require.LessOrEqual(t, len(plans), 2, "the refusing ones the terms filter drops cost at most a second round")
	}
	accept := func(terms string, first int, after any) map[string]any {
		return map[string]any{"terms": terms, "accept": true, "first": first, "after": after}
	}
	round("first 50 of 600 accepting", accepting[:50], accept(tag+"yes", 50, nil))
	page, _, _ := pageRead(t, f, operator, document, "actors", accept(tag+"yes", 500, nil))
	trace.forget("ListActorsAdmin")
	round("50 after the 500th accepting", accepting[500:550], accept(tag+"yes", 50, *page.PageInfo.EndCursor))

	_, ids, _ := pageRead(t, f, operator, document, "actors", accept(tag, 50, nil))
	require.Equal(t, accepting[:50], ids, "a refusing account never takes a slot")
	plans := trace.rounds(t, f.pool, operator, "ListActorsAdmin")
	t.Logf("admin transfer first 50 of 800, every fourth refusing: %d rounds, %.0f and %.0f verdicts", len(plans), plans[0].verdicts(),
		plans[len(plans)-1].verdicts())
	require.Len(t, plans, 2, "the refusing ones in the first span cost a second, twice as large")
	_, ids, _ = pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": false, "first": 50})
	require.Equal(t, refusing[:50], ids, "canAcceptTransfer false lists the refusing ones")

	_, _, plain := pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": true, "first": 50})
	require.Zero(t, trace.executed("ListActorsAdminTotal"), "no total without totalCount")
	page, _, withTotal := pageRead(t, f, operator, counted, "actors", map[string]any{"terms": tag, "accept": true, "first": 50})
	require.Equal(t, 600, *page.TotalCount)
	require.Equal(t, plain+1, withTotal, "a selected total is one statement of its own")
	require.Greater(t, trace.verdicts(t, f.pool, operator, "ListActorsAdminTotal"), 800, "a selected total decides every match's account")
	page, _, _ = pageRead(t, f, operator, `query($terms:String){actors(filter:{types:["user"],terms:$terms,admin:true},first:1){totalCount}}`,
		"actors", map[string]any{"terms": tag})
	require.Equal(t, 800, *page.TotalCount, "without the transfer filter, every match")

	page, ids, _ = pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": true, "first": 1000})
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, accepting, pageWalk(t, f, operator, document, "actors", 500, map[string]any{"terms": tag, "accept": true}))
	// refusing accounts between the accepting ones and after the last (the 800th)
	assertServedCursors(t, accepting, servedSizes, servedPages(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": true}))

	// an e-mail term adds no admission of its own: a row kept only through its address stays where READ_USER_PII is allowed,
	// decided in the listing's one evaluator call for the rows the address matched, so one match or 800 never decides
	// the 802 users the other filters cover
	var users int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM "user"`).Scan(&users))
	for _, email := range []string{"xfer-" + tag + "-1@", "xfer-" + tag} {
		trace.forget("ListActorsAdmin")
		_, ids, _ = pageRead(t, f, operator, `query($email:String){actors(filter:{types:["user"],email:$email},first:50){
 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`, "actors", map[string]any{"email": email})
		decided := trace.verdicts(t, f.pool, operator, "ListActorsAdmin")
		t.Logf("admin email filter, %d matches on the page, %d users: %d verdicts", len(ids), users, decided)
		if email == "xfer-"+tag+"-1@" { // one match: the rows the address matched are decided, not the 802 covered users
			require.Less(t, decided, 50, "the address term decides the matched rows, not every covered user")
		}
	}
}

// actors(filter.ids, first: N) above its page faces the spans the page needs, not every id: guests the viewer may not face,
// interleaved in creation order, never take a slot; above the maximum a page is 500 and a cursor, and paging by 500
// reaches every visible actor once in creation order (alkem-io/server-go#237).
func TestActorFacesByIDReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	var batch []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(CASE WHEN n%4=0
	  THEN create_guest_graph('Hidden guest '||n,gen_random_uuid()::text,now()+interval '1 hour')
	  ELSE (create_user_graph(NULL,'ids-'||n||'-'||gen_random_uuid()||'@example.test','Ids','User','Ids user '||n)->>'user_id')::uuid END
	 ORDER BY n) FROM generate_series(1,800) n`).Scan(&batch))
	var visible []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY created_at,id) FROM entity WHERE id=ANY($1) AND entity_type='user'`,
		batch).Scan(&visible))
	handler, trace := pageReadServer(t, f.pool, "ReadSubtreePage", "ReadKeyedFaces", "ReadCardFaces")
	f.handler = handler
	const document = `query($ids:[UUID!]!,$first:Int,$after:String){actors(filter:{ids:$ids},first:$first,after:$after){
 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
	faced := func() (sum int64) {
		for _, rows := range trace.take() {
			sum += rows
		}
		return sum
	}

	trace.take()
	page, ids, _ := pageRead(t, f, f.admin, document, "actors", map[string]any{"ids": batch[:600], "first": 50})
	require.Equal(t, visible[:50], ids, "a hidden guest never takes a slot")
	require.True(t, page.PageInfo.HasNextPage)
	spans := faced()
	t.Logf("actors(ids) first 50 of 600 ids: %d face rows", spans)
	require.LessOrEqual(t, spans, int64(4*51), "the spans the page needs, not 600 faces")

	// a batch that fits its page is faced at once, as before; paged by 50 through the spans it answers the same rows
	_, whole, _ := pageRead(t, f, f.admin, document, "actors", map[string]any{"ids": batch[:400]})
	require.Equal(t, whole, pageWalk(t, f, f.admin, document, "actors", 50, map[string]any{"ids": batch[:400]}))

	page, ids, _ = pageRead(t, f, f.admin, document, "actors", map[string]any{"ids": batch, "first": 1000})
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, visible, pageWalk(t, f, f.admin, document, "actors", 500, map[string]any{"ids": batch}))
	// hidden guests between the users and as the last id (the 800th)
	assertServedCursors(t, visible, servedSizes, servedPages(t, f, f.admin, document, "actors", map[string]any{"ids": batch}))
}

// keysetActors creates n actors in one statement, of the kind build makes for each ordinal n, members of the
// fixture's space where member says so (an expression of n, so the statement makes every actor), and returns them in creation order with the cursor of the actor of the asked kinds
// created just before them.
func keysetActors(t *testing.T, f *inviteFixture, kinds []string, n int, build, member string, args ...any) (before string, actors []uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	var at time.Time
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT created_at,id FROM entity WHERE entity_type::text=ANY($1)
	 ORDER BY created_at DESC,id DESC LIMIT 1`, kinds).Scan(&at, &id))
	before = app.DirectoryCursor{At: at, ID: id}.String()
	_, err := f.pool.Exec(ctx, `WITH made AS MATERIALIZED (SELECT n,`+build+` AS id FROM generate_series(1,`+strconv.Itoa(n)+`) n)
	 INSERT INTO credential(actor_id,resource_id,role) SELECT id,$1::uuid,'member' FROM made WHERE `+member, append([]any{f.space}, args...)...)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY created_at,id) FROM entity
	 WHERE entity_type::text=ANY($1) AND (created_at,id)>($2,$3)`, kinds, at, id).Scan(&actors))
	return before, actors
}

// analyzed refreshes the fixture database's statistics once its rows exist, as autovacuum does on a live database, so
// the plans the tests measure are the ones the rows call for rather than a guess about an empty database.
func analyzed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `ANALYZE`)
	require.NoError(t, err)
}

// actorCursor is the directory cursor of an actor: its place in creation order.
func actorCursor(t *testing.T, f *inviteFixture, actor uuid.UUID) string {
	t.Helper()
	var at time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT created_at FROM entity WHERE id=$1`, actor).Scan(&at))
	return app.DirectoryCursor{At: at, ID: actor}.String()
}

// keysetPage reads first 50 after a cursor and asserts that each of its rounds reads at most twice a span per asked kind
// from the kind's creation-order index, in one walk per kind (the plan may read a kind with few rows left after the cursor
// at once rather than in order), and decides at most that span and the list's own question.
func keysetPage(t *testing.T, f *inviteFixture, trace *verdictTrace, document, root, statement string, kinds int,
	label string, want []uuid.UUID, variables map[string]any) []verdictPlan {
	t.Helper()
	page, ids, _ := pageRead(t, f, f.admin, document, root, variables)
	require.Equal(t, want, ids, label)
	require.True(t, page.PageInfo.HasNextPage, label)
	plans := trace.rounds(t, f.pool, f.admin, statement)
	for i, plan := range plans {
		read, loops := plan.read("idx_entity_actor_created")
		_, mixed := plan.read("idx_entity_mention_keyset")
		t.Logf("%s %s, round %d of %d: %.0f verdicts, %.0f actors read through idx_entity_actor_created in %.0f loops", root, label,
			i+1, len(plans), plan.verdicts(), read, loops)
		span := 51 << i
		require.LessOrEqual(t, read, float64(2*kinds*span), label)
		require.Equal(t, float64(kinds), loops, "one walk per asked kind")
		require.Zero(t, mixed, "never the creation order of every entity, which holds the other kinds in between")
		require.LessOrEqual(t, plan.verdicts(), float64(span+1), "the span and the list's own question")
	}
	return plans
}

// actors(types, first: N) reads rounds of N+1 actors of each asked kind from the creation-order index and decides only the
// round's span: virtual contributors the viewer may not face, interleaved in creation order, never take a slot and cost a
// second round; a late page costs what the first does; a request above the page maximum is served 500 and a cursor, and
// paging by 500 reaches every visible actor once (alkem-io/server-go#237).
func TestActorDirectoryReadsOnlyItsPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	owner, account := inviteUser(t, f.pool, "Hidden agents' owner")
	kinds := []string{"user", "virtual_contributor"}
	// 600 users, then 400 alternating users and virtual contributors the viewer may not face
	before, block := keysetActors(t, f, kinds, 600, `(create_user_graph(NULL,'dir-'||n||'-'||gen_random_uuid()||'@example.test','Dir','User',
	 'Dir user '||n)->>'user_id')::uuid`, "n<0")
	_, mixed := keysetActors(t, f, kinds, 400, `CASE WHEN n%2=0 THEN (create_agent_graph($2,NULL,'Dir agent '||n,'generic','{}','none',
	 p_created_by=>$3)->>'agent_id')::uuid ELSE (create_user_graph(NULL,'dir-b-'||n||'-'||gen_random_uuid()||'@example.test','Dir','User',
	 'Dir user b'||n)->>'user_id')::uuid END`, "n<0", account, owner)
	var users []uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(id ORDER BY created_at,id) FROM entity WHERE id=ANY($1) AND entity_type='user'`,
		mixed).Scan(&users))
	visible := append(slices.Clone(block), users...)
	_, err := f.pool.Exec(t.Context(), `DELETE FROM grant_rule WHERE target_type='virtual_contributor' AND privilege='READ_META'`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	analyzed(t, f.pool)
	handler, trace := pageReadServer(t, f.pool, "DirectoryActors")
	f.handler = handler
	const document = `query($types:[String!],$first:Int,$after:String){actors(filter:{types:$types},first:$first,after:$after){
 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
	vars := func(first int, after string) map[string]any {
		return map[string]any{"types": kinds, "first": first, "after": after}
	}
	cursor := func(i int) string { return actorCursor(t, f, visible[i-1]) }

	require.Len(t, keysetPage(t, f, trace, document, "actors", "DirectoryActors", 2, "first 50 after the fixture", visible[:50], vars(50, before)), 1)
	require.Len(t, keysetPage(t, f, trace, document, "actors", "DirectoryActors", 2, "50 after the 500th", visible[500:550], vars(50, cursor(500))), 1)
	interleaved := keysetPage(t, f, trace, document, "actors", "DirectoryActors", 2, "50 among hidden agents", visible[600:650], vars(50, cursor(600)))
	require.Len(t, interleaved, 2, "the hidden agents in the first span cost a second, twice as large")

	page, ids, _ := pageRead(t, f, f.admin, document, "actors", vars(1000, before))
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, visible, pageWalk(t, f, f.admin, document, "actors", 500, vars(500, before)))
	// hidden agents between the users and as the last actor (the 400th of the mixed block); the walk starts at the fixture
	assertServedCursors(t, visible, servedSizes, servedPages(t, f, f.admin, document, "actors", map[string]any{"types": kinds, "after": before}))
}

// mentionCandidates(first: N) reads rounds of N+1 actors of each mentionable kind from the creation-order index and
// decides only the round's span: actors who may not read the room, interleaved in creation order, never take a slot and
// cost a second round; a late page costs what the first does. With a prefix the name index finds the matches, whose keys a
// round reads after the cursor: the test reports those reads. A request above the page maximum is served 500 and a
// cursor, and paging by 500 reaches every candidate once (alkem-io/server-go#237).
func TestMentionCandidatesReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	tag := "mention-" + uuid.NewString()[:8]
	kinds := []string{"user", "organization", "virtual_contributor", "guest"}
	// 600 members of the room's space, then 400 users of whom every second one is a member
	before, block := keysetActors(t, f, kinds, 600, `(create_user_graph(NULL,'men-'||n||'-'||gen_random_uuid()||'@example.test','Men','User',
	 $2||' a'||lpad(n::text,4,'0'))->>'user_id')::uuid`, "true", tag)
	_, mixed := keysetActors(t, f, kinds, 400, `(create_user_graph(NULL,'men-b-'||n||'-'||gen_random_uuid()||'@example.test','Men','User',
	 $2||' b'||lpad(n::text,4,'0'))->>'user_id')::uuid`, "n%2=1", tag)
	var members []uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(c.actor_id ORDER BY e.created_at,e.id) FROM credential c
	 JOIN entity e ON e.id=c.actor_id WHERE c.actor_id=ANY($1) AND c.resource_id=$2`, mixed, f.space).Scan(&members))
	require.Len(t, members, 200)
	visible := append(slices.Clone(block), members...)
	analyzed(t, f.pool)
	handler, trace := pageReadServer(t, f.pool, "RoomMentionCandidates")
	f.handler = handler
	const document = `query($room:UUID!,$prefix:String!,$first:Int!,$after:String){mentionCandidates(room:$room,prefix:$prefix,first:$first,after:$after){
 edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
	vars := func(prefix string, first int, after string) map[string]any {
		return map[string]any{"room": f.room, "prefix": prefix, "first": first, "after": after}
	}
	cursor := func(i int) string { return actorCursor(t, f, visible[i-1]) }

	page := func(label string, want []uuid.UUID, variables map[string]any) []verdictPlan {
		return keysetPage(t, f, trace, document, "mentionCandidates", "RoomMentionCandidates", len(kinds), label, want, variables)
	}
	require.Len(t, page("first 50 after the fixture", visible[:50], vars("", 50, before)), 1)
	require.Len(t, page("50 after the 500th", visible[500:550], vars("", 50, cursor(500))), 1)
	require.Len(t, page("50 among room outsiders", visible[600:650], vars("", 50, cursor(600))), 2,
		"the outsiders in the first span cost a second round, twice as large")

	// a prefix: the name index's matches carry no creation order, so the round reads their keys after the cursor
	for _, after := range []string{before, cursor(500)} {
		connection, ids, _ := pageRead(t, f, f.admin, document, "mentionCandidates", vars(tag, 50, after))
		require.True(t, connection.PageInfo.HasNextPage)
		plans := trace.rounds(t, f.pool, f.admin, "RoomMentionCandidates")
		require.Len(t, plans, 1)
		// each name match's key is probed once for its place after the cursor, however the plan finds the matches
		_, matches := plans[0].read("entity_pkey")
		t.Logf("mentionCandidates prefix, %d served: 1 round, %.0f verdicts, %.0f name matches probed after the cursor",
			len(ids), plans[0].verdicts(), matches)
		require.LessOrEqual(t, plans[0].verdicts(), float64(51+1), "the room's READ and the span's faces")
	}

	connection, ids, _ := pageRead(t, f, f.admin, document, "mentionCandidates", vars("", 1000, before))
	require.Len(t, ids, 500)
	require.True(t, connection.PageInfo.HasNextPage)
	walked := pageWalk(t, f, f.admin, document, "mentionCandidates", 500, vars("", 500, before))
	require.Equal(t, visible, walked)
	// room outsiders between the members and as the last user (the 400th of the second block); the walk starts at the fixture
	assertServedCursors(t, visible, servedSizes, servedPages(t, f, f.admin, document, "mentionCandidates",
		map[string]any{"room": f.room, "prefix": "", "after": before}))
}
