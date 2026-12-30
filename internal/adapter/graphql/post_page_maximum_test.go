package graphql_test

import (
	"context"
	"encoding/json"
	"math"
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

// A client that asks spacePosts or Post.responses for N rows gets N rows up to the list's own page maximum of 500 (public
// #237), so a request above the old shared ceiling of 100 gets its rows. A request above the maximum, the
// largest page size a client can send included, is not refused: it gets 500 rows, a next page and a cursor, and paging to the
// end returns every row once. A size below one is invalid, even where no row reads the page.
func TestPostListsServeTheRequestedPageSizeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var parent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
	 SELECT create_entity_with_profile('post',$1,'maximum-parent','Maximum parent',p_created_by=>$2),'text','text' RETURNING id`, f.space, f.admin).Scan(&parent))
	_, err := f.pool.Exec(ctx, `INSERT INTO post(id,content_kind,sort_order)
	 SELECT create_entity_with_profile('post',$1,'maximum-response-'||n,'Maximum response',p_created_by=>$2),'text',n FROM generate_series(1,620) n`, parent, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO post(id,content_kind,sort_order)
	 SELECT create_entity_with_profile('post',$1,'maximum-post-'||n,'Maximum post',p_created_by=>$2),'text',n FROM generate_series(1,620) n`, f.space, f.admin)
	require.NoError(t, err)
	reader := &app.SubtreeService{Repository: f.store, Faces: f.store}
	boot := &app.BootService{Repository: f.store, Reader: reader}
	posts := &app.PostService{Repository: f.store, Boot: boot}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Boot: boot, Subtree: reader, Post: posts}}}), true, false)
	type page struct {
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
		Edges []struct{ Node struct{ ID uuid.UUID } }
	}
	for _, tc := range []struct {
		name, doc string
		rows      int
	}{
		{"spacePosts", `query($space:UUID!,$first:Int!,$after:String){page:spacePosts(space:$space,first:$first,after:$after){pageInfo{hasNextPage endCursor} edges{node{id}}}}`, 621}, // the posts and the one that holds the responses
		{"Post.responses", `query($parent:UUID!,$first:Int!,$after:String){page:post(id:$parent){responses(first:$first,after:$after){pageInfo{hasNextPage endCursor} edges{node{id}}}}}`, 620},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ask := func(first int, after *string) page {
				r := f.do(t, f.admin, tc.doc, map[string]any{"space": f.space, "parent": parent, "first": first, "after": after})
				require.Empty(t, r.Errors, "first=%d", first)
				raw := r.Data["page"]
				if tc.name == "Post.responses" {
					var post struct{ Responses json.RawMessage }
					require.NoError(t, json.Unmarshal(raw, &post))
					raw = post.Responses
				}
				var result page
				require.NoError(t, json.Unmarshal(raw, &result))
				return result
			}
			require.Len(t, ask(50, nil).Edges, 50)
			require.Len(t, ask(101, nil).Edges, 101, "101 rows were refused under the old ceiling of 100")
			require.Len(t, ask(500, nil).Edges, 500)
			for _, first := range []int{501, 1000, math.MaxInt32} {
				clamped := ask(first, nil)
				require.Len(t, clamped.Edges, 500, "first=%d gets the page maximum, not a refusal", first)
				require.True(t, clamped.PageInfo.HasNextPage)
				require.NotNil(t, clamped.PageInfo.EndCursor)
			}
			seen := map[uuid.UUID]bool{}
			var after *string
			for pages := 0; ; pages++ {
				require.Less(t, pages, 5, "paging by the page maximum ends")
				current := ask(500, after)
				for _, edge := range current.Edges {
					require.False(t, seen[edge.Node.ID], "a row is served once")
					seen[edge.Node.ID] = true
				}
				if !current.PageInfo.HasNextPage {
					break
				}
				after = current.PageInfo.EndCursor
			}
			require.Len(t, seen, tc.rows, "paging to the end returns every row")
			for _, first := range []int{0, -1} {
				f.refused(t, f.do(t, f.admin, tc.doc, map[string]any{"space": f.space, "parent": parent, "first": first}), "VALIDATION")
			}
		})
	}
	// responses(first:0) under a page with no rows: the size is refused before any parent asks for it
	f.refused(t, f.do(t, f.admin, `query($space:UUID!){spacePosts(space:$space,tags:["no-such-tag"],first:1){edges{node{responses(first:0){edges{node{id}}}}}}}`,
		map[string]any{"space": f.space}), "VALIDATION")
}

// pageRowTrace counts the rows each post page statement returns.
type pageRowTrace struct {
	postgres.SQLTracer
	mu   sync.Mutex
	rows []int64
}

type pageRowKey struct{}

func (p *pageRowTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = p.SQLTracer.TraceQueryStart(ctx, conn, data)
	if name := pgscope.StatementName(data.SQL); name == "ReadPosts" || name == "ReadManualPostFeed" {
		ctx = context.WithValue(ctx, pageRowKey{}, true)
	}
	return ctx
}

func (p *pageRowTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if counted, _ := ctx.Value(pageRowKey{}).(bool); counted {
		p.mu.Lock()
		p.rows = append(p.rows, data.CommandTag.RowsAffected())
		p.mu.Unlock()
	}
	p.SQLTracer.TraceQueryEnd(ctx, conn, data)
}

// A page of N posts is N+1 rows read from the database (the extra one says a next page exists), however long the list is.
func TestPostPageReadsOnlyItsRowsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO post(id,content_kind,sort_order)
	 SELECT create_entity_with_profile('post',$1,'rows-post-'||n,'Rows post',p_created_by=>$2),'text',n FROM generate_series(1,620) n`, f.space, f.admin)
	require.NoError(t, err)
	trace := &pageRowTrace{}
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
	reader := &app.SubtreeService{Repository: store, Faces: store}
	boot := &app.BootService{Repository: store, Reader: reader}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Boot: boot, Subtree: reader, Post: &app.PostService{Repository: store, Boot: boot}}}}), true, false)
	for _, tc := range []struct{ first, served, read int }{{50, 50, 51}, {120, 120, 121}, {1000, 500, 501}} {
		trace.rows = nil
		r := f.do(t, f.admin, `query($space:UUID!,$first:Int!){spacePosts(space:$space,first:$first){edges{node{id}}}}`,
			map[string]any{"space": f.space, "first": tc.first})
		require.Empty(t, r.Errors)
		var page struct{ Edges []json.RawMessage }
		require.NoError(t, json.Unmarshal(r.Data["spacePosts"], &page))
		require.Len(t, page.Edges, tc.served, "first=%d", tc.first)
		require.Equal(t, []int64{int64(tc.read)}, trace.rows, "first=%d reads its page, not the list of 620", tc.first)
	}
}
