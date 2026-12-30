package graphql_test

import (
	"context"
	"encoding/json"
	"slices"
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
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

// statementRowTrace counts the rows each named statement returns.
type statementRowTrace struct {
	postgres.SQLTracer
	names []string
	mu    sync.Mutex
	rows  []int64
}

type statementRowKey struct{}

func (s *statementRowTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = s.SQLTracer.TraceQueryStart(ctx, conn, data)
	if slices.Contains(s.names, pgscope.StatementName(data.SQL)) {
		ctx = context.WithValue(ctx, statementRowKey{}, true)
	}
	return ctx
}

func (s *statementRowTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if traced, _ := ctx.Value(statementRowKey{}).(bool); traced {
		s.mu.Lock()
		s.rows = append(s.rows, data.CommandTag.RowsAffected())
		s.mu.Unlock()
	}
	s.SQLTracer.TraceQueryEnd(ctx, conn, data)
}

func (s *statementRowTrace) take() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.rows
	s.rows = nil
	return rows
}

// tracedStore is a registered store on its own pool of the fixture's database whose named statements' rows are counted
// and whose executions are kept for replay.
func tracedStore(t *testing.T, pool *pgxpool.Pool, names ...string) (*postgres.Store, *verdictTrace) {
	t.Helper()
	trace := &verdictTrace{names: names, sent: map[string][]pgx.TraceQueryStartData{}}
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
	return store, trace
}

// Space.subspaces(first: N) reads N children (500 at most) of a space with 603, not all of them (alkem-io/server-go#237).
func TestSpaceSubspacesReadOnlyTheirFirstOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `SELECT create_space_graph($1,'rows-sub-'||n||'-'||gen_random_uuid(),'Rows child '||n,$2::jsonb,NULL,$3)
	 FROM generate_series(1,600) n`, f.space, spaceWriteFacts, f.admin)
	require.NoError(t, err)
	store, trace := tracedStore(t, f.pool, "ReadSpaceChildren")
	reader := &app.SubtreeService{Repository: store, Faces: store}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Boot: &app.BootService{Repository: store, Reader: reader}, Subtree: reader}}}), true, false)
	for _, tc := range []struct{ first, served int }{{50, 50}, {200, 200}, {1000, app.SubspacesLimit}} {
		trace.take()
		r := f.do(t, f.admin, `query($id:UUID!,$first:Int){node(id:$id){... on Space{subspaces(first:$first){id}}}}`,
			map[string]any{"id": f.space, "first": tc.first})
		require.Empty(t, r.Errors)
		var node struct{ Subspaces []struct{ ID uuid.UUID } }
		require.NoError(t, json.Unmarshal(r.Data["node"], &node))
		require.Len(t, node.Subspaces, tc.served, "first=%d", tc.first)
		require.Equal(t, []int64{int64(tc.served)}, trace.take(), "first=%d reads its children, not the 603", tc.first)
	}
}

// candidates(entry: DIRECT, first: N) reads one round of N+1 candidates of 603 and faces only those; a late page is one
// round too; a request above the page maximum gets 500 rows and a next page; paging to the end returns every candidate once
// (alkem-io/server-go#237). A candidate's promote fact and name sit in other tables than its source credential, so each
// round reads the sources' credential keys after the cursor: the test reports those reads.
func TestDirectCandidatesReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,issued_by)
	 SELECT (create_user_graph(NULL,'rows-'||n||'-'||gen_random_uuid()||'@example.test','Rows','Candidate '||n,'Rows candidate '||lpad(n::text,4,'0'))->>'user_id')::uuid,
	  'member',$1,$2 FROM generate_series(1,600) n`, f.space, f.admin)
	require.NoError(t, err)
	store, trace := tracedStore(t, f.pool, "DirectCandidates")
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(), Resolvers: &resolver.Resolver{Svc: &app.Services{
		Boot:            &app.BootService{Reader: &app.SubtreeService{Repository: store, Accounts: store}, Repository: store},
		Viewer:          &app.ViewerService{Reader: store},
		MembershipRoles: &app.MembershipRoleService{Tx: store, Candidates: store, Reader: store},
		Membership:      &app.MembershipService{Repository: store, Reader: store},
	}}}), true, false)
	var after500 *string
	for _, tc := range []struct {
		first, served, read int
		after               **string
	}{{50, 50, 51, nil}, {500, 500, 501, nil}, {50, 50, 51, &after500}, {1000, 500, 501, nil}} {
		trace.take()
		trace.forget("DirectCandidates")
		var after *string
		if tc.after != nil {
			after = *tc.after
		}
		page := f.candidates(t, f.admin, f.subspace, "member", tc.first, after, nil)
		require.Empty(t, page.Errors)
		require.Len(t, page.Data.Candidates.Edges, tc.served, "first=%d", tc.first)
		require.True(t, page.Data.Candidates.PageInfo.HasNextPage)
		require.Equal(t, []int64{int64(tc.read)}, trace.take(), "first=%d is one round of its page, not the 603 candidates", tc.first)
		if tc.first == 500 {
			after500 = page.Data.Candidates.PageInfo.EndCursor
		}
		if tc.first == 50 {
			plans := trace.rounds(t, f.pool, f.admin, "DirectCandidates")
			keys, _ := plans[0].read("credential_holders_typed")
			t.Logf("candidates(DIRECT) first 50 (after the 500th: %t): 1 round of 51, %.0f source credential keys read", tc.after != nil, keys)
		}
	}
	// the witnesses' lower-case names sort after the row candidates; capitalized, the row candidates end the list
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET display_name=initcap(display_name),updated_at=now() WHERE entity_id=ANY($1)`,
		[]uuid.UUID{f.admin, f.member, f.outsider})
	require.NoError(t, err)
	seen := map[uuid.UUID]bool{}
	var all []uuid.UUID
	var after *string
	for pages := 0; ; pages++ {
		require.Less(t, pages, 3, "paging by the page maximum ends")
		page := f.candidates(t, f.admin, f.subspace, "member", 500, after, nil)
		require.Empty(t, page.Errors)
		for _, edge := range page.Data.Candidates.Edges {
			require.False(t, seen[edge.Node.ID], "a candidate is served once")
			seen[edge.Node.ID] = true
			all = append(all, edge.Node.ID)
		}
		if !page.Data.Candidates.PageInfo.HasNextPage {
			break
		}
		after = page.Data.Candidates.PageInfo.EndCursor
	}
	require.Len(t, seen, 603, "the 600 members, the admin, the member and the outsider")

	// candidates that already hold the role on the subspace are refused inside the scan: every seventh row candidate and
	// the last five, which end the list
	var refused []uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH r AS (INSERT INTO credential(actor_id,role,resource_id,issued_by)
	 SELECT p.entity_id,'member',$1,$2 FROM profile p JOIN entity e ON e.id=p.entity_id AND e.entity_type='user'
	 WHERE p.display_name ~ '^Rows candidate [0-9]{4}$'
	  AND (substr(p.display_name,16)::int%7=0 OR substr(p.display_name,16)::int>595) RETURNING actor_id)
	 SELECT array_agg(actor_id) FROM r`, f.subspace, f.admin).Scan(&refused))
	require.Len(t, refused, 85+5)
	require.Subset(t, refused, all[len(all)-5:], "the refused five end the list")
	expected := slices.DeleteFunc(slices.Clone(all), func(id uuid.UUID) bool { return slices.Contains(refused, id) })
	assertServedCursors(t, expected, []int{7, 50, 333}, func(first int, after *string) chunkPage {
		page := f.candidates(t, f.admin, f.subspace, "member", first, after, nil)
		require.Empty(t, page.Errors)
		var served chunkPage
		for _, edge := range page.Data.Candidates.Edges {
			served.Edges = append(served.Edges, struct{ Node struct{ ID uuid.UUID } }{Node: struct{ ID uuid.UUID }{ID: edge.Node.ID}})
		}
		served.PageInfo.HasNextPage, served.PageInfo.EndCursor = page.Data.Candidates.PageInfo.HasNextPage, page.Data.Candidates.PageInfo.EndCursor
		return served
	})
}
