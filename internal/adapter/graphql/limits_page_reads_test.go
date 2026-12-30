package graphql_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"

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

// verdictTrace keeps each named statement's last SQL and arguments, to replay it under EXPLAIN ANALYZE, and the rows
// each of its executions returned.
type verdictTrace struct {
	postgres.SQLTracer
	names []string
	mu    sync.Mutex
	sent  map[string]pgx.TraceQueryStartData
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
	v.sent[name] = pgx.TraceQueryStartData{SQL: sql, Args: args}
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

// verdictPlan is an EXPLAIN (ANALYZE, FORMAT JSON) node: an authz_evaluate scan's rows are the verdicts it returned.
type verdictPlan struct {
	Function string        `json:"Function Name"`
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

// verdicts replays the named statement's last execution as the viewer and counts the verdicts its evaluator calls
// returned: every demand the statement decided, the page's candidates among them.
func (v *verdictTrace) verdicts(t *testing.T, pool *pgxpool.Pool, viewer uuid.UUID, name string) int {
	t.Helper()
	ctx := t.Context()
	v.mu.Lock()
	sent, ok := v.sent[name]
	v.mu.Unlock()
	require.True(t, ok, "%s was executed", name)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, viewer.String())
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sent.SQL, sent.Args...).Scan(&raw))
	var plans []struct{ Plan verdictPlan }
	require.NoError(t, json.Unmarshal(raw, &plans))
	return int(plans[0].Plan.verdicts())
}

// pageReadServer serves the membership and actor lists from a store on its own pool of the fixture's database whose named
// statements the returned trace keeps.
func pageReadServer(t *testing.T, pool *pgxpool.Pool, names ...string) (http.Handler, *verdictTrace) {
	t.Helper()
	trace := &verdictTrace{names: names, sent: map[string]pgx.TraceQueryStartData{}}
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
		ActorDirectory: &app.ActorDirectory{Repo: store, Reader: store}}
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

// members(first: N) decides N+1 of 600 holders, not all of them: agents the viewer may not face, interleaved by name, never
// take a slot and cost only the next span; totalCount is counted only when selected; a request above the page maximum
// is served 500 and a cursor, and paging by 500 reaches every member once (alkem-io/server-go#237).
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
	  $1::uuid,'member' FROM generate_series(1,600,3) n`, f.space, users, account, tag, owner)
	require.NoError(t, err)
	// isolated: this database withholds the agents' public READ_META, so the viewer may face none of them
	_, err = f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE target_type='virtual_contributor' AND privilege='READ_META'`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	handler, trace := pageReadServer(t, f.pool, "GetMembershipActors")
	f.handler = handler
	const document = `query($resource:UUID!,$first:Int,$after:String,$terms:String,$actorType:String){
 members(resource:$resource,first:$first,after:$after,terms:$terms,actorType:$actorType){edges{node{actor{id}}} pageInfo{hasNextPage endCursor}}}`
	const counted = `query($resource:UUID!,$first:Int,$terms:String){members(resource:$resource,first:$first,terms:$terms){
 totalCount edges{node{actor{id}}} pageInfo{hasNextPage endCursor}}}`
	vars := func(first int) map[string]any {
		return map[string]any{"resource": f.space, "first": first, "terms": tag}
	}

	// every candidate readable: one span of first+1 holders and the resource's own question
	users50 := vars(50)
	users50["actorType"] = "user"
	page, ids, _ := pageRead(t, f, f.admin, document, "members", users50)
	require.Equal(t, users[:50], ids)
	require.True(t, page.PageInfo.HasNextPage)
	readable := trace.verdicts(t, f.pool, f.admin, "GetMembershipActors")
	t.Logf("members first 50 of 600 readable: %d verdicts", readable)
	require.LessOrEqual(t, readable, 4*51, "a page's worth of holders, not 600")

	// the agents interleaved by name are refused faces: the page is the first 50 users, the next span pays for them
	_, ids, _ = pageRead(t, f, f.admin, document, "members", vars(50))
	require.Equal(t, users[:50], ids, "an agent the viewer may not face never takes a slot")
	mixed := trace.verdicts(t, f.pool, f.admin, "GetMembershipActors")
	t.Logf("members first 50 of 800 with 200 hidden agents: %d verdicts", mixed)
	require.Greater(t, mixed, readable, "the hidden agents were candidates and were decided")
	require.LessOrEqual(t, mixed, 4*51)

	// totalCount only when selected, in the same one statement
	_, _, plain := pageRead(t, f, f.admin, document, "members", vars(50))
	page, _, withTotal := pageRead(t, f, f.admin, counted, "members", vars(50))
	require.Equal(t, 600, *page.TotalCount, "the faceable holders, the hidden agents not counted")
	require.Equal(t, plain, withTotal, "the count adds no statement")
	require.Greater(t, trace.verdicts(t, f.pool, f.admin, "GetMembershipActors"), 800, "a selected total decides every holder")

	// above the maximum: 500 and a cursor; by 500 every member once, in order
	page, ids, _ = pageRead(t, f, f.admin, document, "members", vars(1000))
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, users, pageWalk(t, f, f.admin, document, "members", 500, vars(500)))
}

// requests(first: N) decides N+1 of 600 invitations, not all of them; under the actor key, requests on spaces the viewer
// may not read never take a slot and cost only the next span; totalCount is counted only when selected; paging by 500
// reaches every request once (alkem-io/server-go#237).
func TestRequestsReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	var invitees []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,'req-'||n||'-'||gen_random_uuid()||'@example.test',
	 'Rows','Invitee','Rows invitee '||n)->>'user_id')::uuid ORDER BY n) FROM generate_series(1,600) n`).Scan(&invitees))
	f.invite(t, f.admin, map[string]any{"actors": invitees})
	// one invitee on six spaces, newest last; the viewer administers the first, third and fifth only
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
		if i%2 == 0 {
			f.grant(t, viewer, space, "admin")
			readable = append(readable, data.Invite[0].Request.ID)
		}
	}
	slices.Reverse(readable) // newest first
	handler, trace := pageReadServer(t, f.pool, "MembershipRequestsPage")
	f.handler = handler
	const document = `query($resource:UUID,$actor:UUID,$first:Int,$after:String){requests(resource:$resource,actor:$actor,first:$first,after:$after){
 edges{node{id}} pageInfo{hasNextPage endCursor}}}`
	const counted = `query($resource:UUID,$actor:UUID,$first:Int){requests(resource:$resource,actor:$actor,first:$first){
 totalCount edges{node{id}} pageInfo{hasNextPage endCursor}}}`

	page, ids, _ := pageRead(t, f, f.admin, document, "requests", map[string]any{"resource": f.space, "first": 50})
	require.Len(t, ids, 50)
	require.True(t, page.PageInfo.HasNextPage)
	decided := trace.verdicts(t, f.pool, f.admin, "MembershipRequestsPage")
	t.Logf("requests first 50 of 600: %d verdicts", decided)
	require.LessOrEqual(t, decided, 4*51, "a page's worth of requests, not 600")

	_, _, plain := pageRead(t, f, f.admin, document, "requests", map[string]any{"resource": f.space, "first": 50})
	page, _, withTotal := pageRead(t, f, f.admin, counted, "requests", map[string]any{"resource": f.space, "first": 50})
	require.Equal(t, 600, *page.TotalCount)
	require.Equal(t, plain, withTotal, "the count adds no statement")
	require.Greater(t, trace.verdicts(t, f.pool, f.admin, "MembershipRequestsPage"), 600, "a selected total decides every request")

	page, ids, _ = pageRead(t, f, f.admin, document, "requests", map[string]any{"resource": f.space, "first": 1000})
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
}

// actors(admin, canAcceptTransfer) decides TRANSFER_RESOURCE_ACCEPT on the accounts a page needs, not every match's:
// refused accounts interleaved by handle never take a slot; totalCount is counted only when selected; paging by 500
// reaches every passing actor once (alkem-io/server-go#237).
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
	handler, trace := pageReadServer(t, f.pool, "ListActorsAdmin")
	f.handler = handler
	const document = `query($terms:String,$accept:Boolean,$first:Int,$after:String){actors(filter:{types:["user"],terms:$terms,canAcceptTransfer:$accept},
 first:$first,after:$after){edges{node{id}} pageInfo{hasNextPage endCursor}}}`
	const counted = `query($terms:String,$accept:Boolean,$first:Int){actors(filter:{types:["user"],terms:$terms,canAcceptTransfer:$accept},first:$first){
 totalCount edges{node{id}} pageInfo{hasNextPage endCursor}}}`

	page, ids, _ := pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag + "yes", "accept": true, "first": 50})
	require.Equal(t, accepting[:50], ids)
	require.True(t, page.PageInfo.HasNextPage)
	passing := trace.verdicts(t, f.pool, operator, "ListActorsAdmin")
	t.Logf("admin transfer first 50 of 600 accepting: %d verdicts (admission, the span's accounts, the page's READ_USER_PII)", passing)
	require.LessOrEqual(t, passing, 4*51, "a page's worth of accounts, not 600")

	_, ids, _ = pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": true, "first": 50})
	require.Equal(t, accepting[:50], ids, "a refusing account never takes a slot")
	mixed := trace.verdicts(t, f.pool, operator, "ListActorsAdmin")
	t.Logf("admin transfer first 50 of 800, every fourth refusing: %d verdicts", mixed)
	require.Less(t, mixed, 600, "never every match's account")
	_, ids, _ = pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": false, "first": 50})
	require.Equal(t, refusing[:50], ids, "canAcceptTransfer false lists the refusing ones")

	_, _, plain := pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": true, "first": 50})
	page, _, withTotal := pageRead(t, f, operator, counted, "actors", map[string]any{"terms": tag, "accept": true, "first": 50})
	require.Equal(t, 600, *page.TotalCount)
	require.Equal(t, plain, withTotal, "the count adds no statement")
	require.Greater(t, trace.verdicts(t, f.pool, operator, "ListActorsAdmin"), 800, "a selected total decides every match's account")
	page, _, _ = pageRead(t, f, operator, `query($terms:String){actors(filter:{types:["user"],terms:$terms,admin:true},first:1){totalCount}}`,
		"actors", map[string]any{"terms": tag})
	require.Equal(t, 800, *page.TotalCount, "without the transfer filter, every match")

	page, ids, _ = pageRead(t, f, operator, document, "actors", map[string]any{"terms": tag, "accept": true, "first": 1000})
	require.Len(t, ids, 500)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, accepting, pageWalk(t, f, operator, document, "actors", 500, map[string]any{"terms": tag, "accept": true}))

	// an e-mail term adds no admission of its own: a row kept only through its address stays where READ_USER_PII is allowed,
	// decided in the listing's one evaluator call for the rows the address matched, so one match or 800 never decides
	// the 802 users the other filters cover
	var users int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM "user"`).Scan(&users))
	for _, email := range []string{"xfer-" + tag + "-1@", "xfer-" + tag} {
		_, ids, _ = pageRead(t, f, operator, `query($email:String){actors(filter:{types:["user"],email:$email},first:50){
 edges{node{id}} pageInfo{hasNextPage endCursor}}}`, "actors", map[string]any{"email": email})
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
 edges{node{id}} pageInfo{hasNextPage endCursor}}}`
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
}
