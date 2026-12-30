package graphql_test

import (
	"context"
	"encoding/json"
	"math"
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

// statementRows counts the rows each named statement returns.
type statementRows struct {
	postgres.SQLTracer
	mu   sync.Mutex
	rows map[string]int64
}

type statementNameKey struct{}

func (s *statementRows) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(s.SQLTracer.TraceQueryStart(ctx, conn, data), statementNameKey{}, pgscope.StatementName(data.SQL))
}

func (s *statementRows) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if name, _ := ctx.Value(statementNameKey{}).(string); name != "" {
		s.mu.Lock()
		s.rows[name] += data.CommandTag.RowsAffected()
		s.mu.Unlock()
	}
	s.SQLTracer.TraceQueryEnd(ctx, conn, data)
}

// Each spaces list serves a request above its own page maximum of 500 (public #237, the user 2026-12-29):
// spaces, subtree and walk answer 500 rows, a next page and a cursor, and paging to the end returns every row once;
// Space.subspaces answers 500; readMeta and actors(ids) answer every id however many are named; first < 1 stays invalid.
func TestSpaceListsServeAboveTheirMaximumOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	const children = 620
	for from := 1; from <= children; from += 50 { // short statements: one long one grows its deferred checks
		_, err := f.pool.Exec(ctx, `SELECT create_space_graph($1,'max-'||g||'-'||left(gen_random_uuid()::text,6),'Maximum child '||g,$2::jsonb,NULL,$3,p_creator_roles=>false)
		 FROM generate_series($4::int,least($4::int+49,$5::int)) g`, f.second, spaceWriteFacts, f.admin, from, children)
		require.NoError(t, err)
	}
	type page struct {
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
		Edges []struct{ Node struct{ ID uuid.UUID } }
	}
	for _, tc := range []struct{ name, doc string }{
		{"spaces", `query($root:UUID!,$first:Int!,$after:String){page:spaces(filter:{parent:$root},first:$first,after:$after){pageInfo{hasNextPage endCursor} edges{node{id}}}}`},
		{"subtree", `query($root:UUID!,$first:Int!,$after:String){page:subtree(root:$root,maxDepth:1,first:$first,after:$after){pageInfo{hasNextPage endCursor} edges{node{id}}}}`},
		{"walk", `query($root:UUID!,$first:Int!,$after:String){page:walk(root:$root,types:["space"],maxDepth:1,first:$first,after:$after){pageInfo{hasNextPage endCursor} edges{node{id}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ask := func(first int, after *string) page {
				t.Helper()
				r := f.do(t, f.admin, tc.doc, map[string]any{"root": f.second, "first": first, "after": after})
				require.Empty(t, r.Errors, "first=%d", first)
				var result page
				require.NoError(t, json.Unmarshal(r.Data["page"], &result))
				return result
			}
			require.Len(t, ask(50, nil).Edges, 50)
			for _, first := range []int{501, 5000, math.MaxInt32} {
				clamped := ask(first, nil)
				require.Len(t, clamped.Edges, 500, "first=%d gets the page maximum, not a refusal", first)
				require.True(t, clamped.PageInfo.HasNextPage)
				require.NotNil(t, clamped.PageInfo.EndCursor)
			}
			seen := map[uuid.UUID]bool{}
			var after *string
			for pages := 0; ; pages++ {
				require.Less(t, pages, 3, "paging by the page maximum ends")
				current := ask(5000, after)
				for _, edge := range current.Edges {
					require.False(t, seen[edge.Node.ID], "a row is served once")
					seen[edge.Node.ID] = true
				}
				if !current.PageInfo.HasNextPage {
					break
				}
				after = current.PageInfo.EndCursor
			}
			require.Len(t, seen, children, "paging to the end returns every child")
			f.refused(t, f.do(t, f.admin, tc.doc, map[string]any{"root": f.second, "first": 0}), "VALIDATION")
		})
	}

	var ids []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id) FROM entity WHERE parent_id=$1 AND entity_type='space'`, f.second).Scan(&ids))
	require.Len(t, ids, children)
	t.Run("Space.subspaces", func(t *testing.T) {
		r := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{wide:subspaces(first:800){id} plain:subspaces{id}}}}`, map[string]any{"id": f.second})
		require.Empty(t, r.Errors, "first above the maximum is not refused")
		var node struct{ Wide, Plain []struct{ ID uuid.UUID } }
		require.NoError(t, json.Unmarshal(r.Data["node"], &node))
		require.Len(t, node.Wide, app.SubspacesLimit, "first 800 is the list's maximum of 500")
		require.Len(t, node.Plain, 60, "the schema default")
		for _, first := range []int{0, -1} {
			f.refused(t, f.do(t, f.admin, `query($id:UUID!,$first:Int){node(id:$id){... on Space{subspaces(first:$first){id}}}}`,
				map[string]any{"id": f.second, "first": first}), "VALIDATION")
		}
	})
	t.Run("readMeta of more ids than a page", func(t *testing.T) {
		named := slices.Clone(ids)
		for range 180 {
			named = append(named, uuid.New()) // unknown ids answer nothing, and count towards the old 500
		}
		r := f.do(t, f.admin, `query($ids:[UUID!]!){readMeta(ids:$ids){id}}`, map[string]any{"ids": named})
		require.Empty(t, r.Errors, "800 ids are not refused")
		var entries []struct{ ID uuid.UUID }
		require.NoError(t, json.Unmarshal(r.Data["readMeta"], &entries))
		require.Len(t, entries, children, "every known id answers")
	})
	t.Run("recentSpaces above the maximum", func(t *testing.T) {
		r := f.do(t, f.member, `{viewer{recentSpaces(first:600){space{id}}}}`, nil)
		require.Empty(t, r.Errors, "first 600 is not refused")
	})
}

// actors(filter:{ids}) answers every id: the old 500 refused a longer list; its page is the list's maximum with a cursor
// (#237).
func TestActorsByIDTakesAnyNumberOfIDsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: &app.ActorDirectory{Repo: f.store, Reader: f.store}}}}), true, false)
	f.handler = handler
	named := make([]uuid.UUID, 0, 800)
	named = append(named, f.admin, f.member)
	for range 798 {
		named = append(named, uuid.New())
	}
	r := f.do(t, f.admin, `query($ids:[UUID!]!){actors(filter:{ids:$ids},first:800){edges{node{id}} pageInfo{hasNextPage}}}`, map[string]any{"ids": named})
	require.Empty(t, r.Errors, "800 ids are not refused")
	var page struct {
		Edges []struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(r.Data["actors"], &page))
	got := make([]uuid.UUID, 0, len(page.Edges))
	for _, edge := range page.Edges {
		got = append(got, edge.Node.ID)
	}
	require.ElementsMatch(t, []uuid.UUID{f.admin, f.member}, got, "the known actors among them")
}

// A spaces page of N rows reads about N rows from the database, however long the list is; above the maximum it reads the
// maximum's page (#237: the database reads only the page).
func TestSpacesPageReadsOnlyItsRowsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	const children = 620
	for from := 1; from <= children; from += 50 {
		_, err := f.pool.Exec(ctx, `SELECT create_space_graph($1,'rows-'||g||'-'||left(gen_random_uuid()::text,6),'Rows child '||g,$2::jsonb,NULL,$3,p_creator_roles=>false)
		 FROM generate_series($4::int,least($4::int+49,$5::int)) g`, f.second, spaceWriteFacts, f.admin, from, children)
		require.NoError(t, err)
	}
	trace := &statementRows{rows: map[string]int64{}}
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Repository: store, Reader: reader}}}}), true, false)
	for _, tc := range []struct{ first, served int }{{50, 50}, {120, 120}, {5000, 500}} {
		trace.mu.Lock()
		clear(trace.rows)
		trace.mu.Unlock()
		r := f.do(t, f.admin, `query($root:UUID!,$first:Int!){spaces(filter:{parent:$root},first:$first){edges{node{id}}}}`,
			map[string]any{"root": f.second, "first": tc.first})
		require.Empty(t, r.Errors)
		var page struct{ Edges []json.RawMessage }
		require.NoError(t, json.Unmarshal(r.Data["spaces"], &page))
		require.Len(t, page.Edges, tc.served, "first=%d", tc.first)
		trace.mu.Lock()
		read := trace.rows["ReadSubtreePage"]
		trace.mu.Unlock()
		require.Equal(t, int64(tc.served+1), read, "first=%d reads its page and the row that says a next page exists, not the list of %d", tc.first, children)
	}
}
