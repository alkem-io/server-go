package graphql_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// A selected totalCount equals the full readable page walk under the same arguments, the pages
// and cursors are the same with and without it, both shapes count it only when it is selected, and the
// total adds no statement (budgets.tsv:76-77).
const activityTotalQuery = `query($space:UUID,$mine:Boolean,$roles:[String!],$types:[String!],$excludeTypes:[String!],$after:String){
 activity(space:$space,mine:$mine,roles:$roles,types:$types,excludeTypes:$excludeTypes,first:2,after:$after){
  edges{cursor node{id}} pageInfo{hasNextPage endCursor} %s }}`

const spaceActivityTotalQuery = `query($space:UUID!,$types:[String!],$after:String){
 spaceActivity(space:$space,types:$types,first:2,after:$after){edges{cursor node{id}} pageInfo{hasNextPage endCursor} %s }}`

type activityTotalPage struct {
	Edges []struct {
		Cursor string
		Node   struct{ ID uuid.UUID }
	}
	PageInfo struct {
		HasNextPage bool
		EndCursor   *string
	}
	TotalCount *int
}

type activityTotalServer struct {
	t       *testing.T
	handler http.Handler
	reads   *withTotals
}

// withTotals records whether each feed read was asked for the total (the statement's with_total).
type withTotals struct {
	app.ActivityReadRepository
	got []bool
}

func (r *withTotals) ActivityPage(ctx context.Context, q app.ActivityQuery) ([]app.ActivityRow, bool, int, error) {
	r.got = append(r.got, q.Total)
	return r.ActivityReadRepository.ActivityPage(ctx, q)
}

// activityTotalHandler serves the activity roots over a pool that counts statements.
func activityTotalHandler(t *testing.T, f *spaceWritesFixture) activityTotalServer {
	t.Helper()
	config := f.pool.Config().Copy()
	config.ConnConfig.Tracer = postgres.SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := registeredStore(t, pgscope.New(pool))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	reads := &withTotals{ActivityReadRepository: store}
	svc := &app.Services{Subtree: reader, ActivityRead: &app.ActivityRead{Repo: reads, Reader: reader}}
	return activityTotalServer{t: t, reads: reads, handler: graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Directives: resolver.Directives(), Resolvers: &resolver.Resolver{Svc: svc}}), true, false)}
}

func (s activityTotalServer) call(caller uuid.UUID, document string, variables map[string]any) spaceWriteResponse {
	s.t.Helper()
	body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
	require.NoError(s.t, err)
	ctx := app.WithActor(s.t.Context(), app.ActorContext{Requester: caller, Effective: caller})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.handler.ServeHTTP(response, request)
	var result spaceWriteResponse
	require.NoError(s.t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	require.Empty(s.t, result.Errors, response.Body.String())
	return result
}

// walk follows endCursor to the end; selection is "totalCount" or "".
func (s activityTotalServer) walk(caller uuid.UUID, root, selection string, variables map[string]any) []activityTotalPage {
	s.t.Helper()
	document := map[string]string{"activity": activityTotalQuery, "spaceActivity": spaceActivityTotalQuery}[root]
	var pages []activityTotalPage
	for after := (*string)(nil); ; {
		vars := maps.Clone(variables)
		if after != nil {
			vars["after"] = *after
		}
		var page activityTotalPage
		require.NoError(s.t, json.Unmarshal(s.call(caller, fmt.Sprintf(document, selection), vars).Data[root], &page))
		pages = append(pages, page)
		if !page.PageInfo.HasNextPage {
			return pages
		}
		after = page.PageInfo.EndCursor
	}
}

func walkedEntries(pages []activityTotalPage) (n int) {
	for _, page := range pages {
		n += len(page.Edges)
	}
	return n
}

func TestActivityTotalCountMatchesPageWalkOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$1)`, f.member, f.first)
	require.NoError(t, err)
	// f.first: 5 seen and 2 excluded by the admin, 2 seen by the member, 1 invisible, 3 about a subject nobody here may READ.
	for _, row := range []struct {
		kind           string
		actor, subject uuid.UUID
		visible        bool
		n              int
	}{{"seen", f.admin, f.first, true, 5}, {"excluded", f.admin, f.first, true, 2}, {"seen", f.member, f.first, true, 2},
		{"seen", f.admin, f.first, false, 1}, {"seen", f.admin, f.foreign, true, 3}} {
		for range row.n {
			_, err := f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility) VALUES($1,$2,$3,$4,$5,$6)`,
				row.kind, row.actor, row.subject, f.first, f.space, row.visible)
			require.NoError(t, err)
		}
	}
	counted := activityTotalHandler(t, f)
	for _, c := range []struct {
		name      string
		caller    uuid.UUID
		root      string
		variables map[string]any
		want      int
	}{
		{"member all", f.member, "activity", map[string]any{}, 9},
		{"member excludeTypes", f.member, "activity", map[string]any{"excludeTypes": []string{"excluded"}}, 7},
		{"member types", f.member, "activity", map[string]any{"types": []string{"seen"}}, 7},
		{"member mine", f.member, "activity", map[string]any{"mine": true}, 2},
		{"member others", f.member, "activity", map[string]any{"mine": false}, 7},
		{"member roles", f.member, "activity", map[string]any{"roles": []string{"member"}}, 9},
		{"member space", f.member, "activity", map[string]any{"space": f.first}, 9},
		{"admin all", f.admin, "activity", map[string]any{}, 9},
		{"admin mine", f.admin, "activity", map[string]any{"mine": true}, 7},
		{"member space subtree", f.member, "spaceActivity", map[string]any{"space": f.space}, 9},
		{"admin space types", f.admin, "spaceActivity", map[string]any{"space": f.first, "types": []string{"seen"}}, 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Both shapes count a selected totalCount; without it the page-only
			// statement runs, so no time is spent on a total nobody asked for.
			counted.reads.got = nil
			pages := counted.walk(c.caller, c.root, "totalCount", c.variables)
			require.NotContains(t, counted.reads.got, false, "a selected totalCount is counted")
			counted.reads.got = nil
			plain := counted.walk(c.caller, c.root, "", c.variables)
			require.NotContains(t, counted.reads.got, true, "without totalCount the page-only statement runs")
			require.Equal(t, c.want, walkedEntries(pages))
			for i, page := range pages {
				require.NotNil(t, page.TotalCount, "page %d", i)
				require.Equal(t, c.want, *page.TotalCount, "page %d", i)
				page.TotalCount = nil
				require.Equal(t, plain[i], page, "the page and its cursors are the same with and without the total")
			}
			// A page past the end still answers the total: an empty page is not a zero total.
			vars := maps.Clone(c.variables)
			vars["after"] = *pages[len(pages)-1].PageInfo.EndCursor
			var exhausted activityTotalPage
			document := map[string]string{"activity": activityTotalQuery, "spaceActivity": spaceActivityTotalQuery}[c.root]
			require.NoError(t, json.Unmarshal(counted.call(c.caller, fmt.Sprintf(document, "totalCount"), vars).Data[c.root], &exhausted))
			require.Empty(t, exhausted.Edges)
			require.Equal(t, c.want, *exhausted.TotalCount)
		})
	}

	t.Run("an empty scope counts zero", func(t *testing.T) {
		empty := counted.walk(f.stranger, "activity", "totalCount", map[string]any{})
		require.Len(t, empty, 1)
		require.Empty(t, empty[0].Edges)
		require.NotNil(t, empty[0].TotalCount)
		require.Zero(t, *empty[0].TotalCount)
	})

	t.Run("the total follows a moved subject", func(t *testing.T) {
		// RescopeMovedPostActivity (post_write.sql:127-135) rewrites scope_id and root_id when movePost transfers a post;
		// the total counts the stored scope, as the page does.
		var subject uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,published_at,published_by)
		 SELECT create_entity_with_profile('post',$1,'total-moved','Moved',NULL,NULL,$2),'text',now(),$2 RETURNING id`, f.first, f.admin).Scan(&subject))
		_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT $1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar
		 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, subject)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id) VALUES('seen',$1,$2,$3,$4),('seen',$1,$2,$3,$4)`,
			f.admin, subject, f.first, f.space)
		require.NoError(t, err)
		total := func(space uuid.UUID) int {
			return *counted.walk(f.admin, "spaceActivity", "totalCount", map[string]any{"space": space})[0].TotalCount
		}
		first, second := total(f.first), total(f.second)
		_, err = f.pool.Exec(ctx, `UPDATE activity SET scope_id=$2,root_id=$3 WHERE subject_id=$1`, subject, f.second, f.space)
		require.NoError(t, err)
		require.Equal(t, first-2, total(f.first))
		require.Equal(t, second+2, total(f.second))
	})

	t.Run("a page serves and anchors on its visible rows only", func(t *testing.T) {
		// 40 rows of f.third, newest first: every fifth one and the oldest four are about a subject the admin may not READ,
		// so hidden rows sit inside the pages and a hidden tail ends the feed
		_, err := f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
		 SELECT 'seen',$1,CASE WHEN n%5=2 OR n>=36 THEN $3::uuid ELSE $2::uuid END,$2,$4,now()-n*interval '1 second' FROM generate_series(0,39) n`,
			f.admin, f.third, f.foreign, f.space)
		require.NoError(t, err)
		var visible []uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY created_at DESC,row_id DESC) FROM activity
		 WHERE scope_id=$1 AND visibility AND subject_id<>$2`, f.third, f.foreign).Scan(&visible))
		require.Len(t, visible, 29)
		assertServedCursors(t, visible, servedSizes, func(first int, after *string) chunkPage {
			var page chunkPage
			require.NoError(t, json.Unmarshal(counted.call(f.admin, `query($space:UUID!,$first:Int,$after:String){spaceActivity(space:$space,
			 first:$first,after:$after){edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`,
				map[string]any{"space": f.third, "first": first, "after": after}).Data["spaceActivity"], &page))
			return page
		})
	})
}

// The total is folded into the feed statement, so selecting it adds no send, for actor/space subjects
// and for the mixed Document/Post hydration shape (budgets.tsv:76-77, max_sql 6).
func TestActivityTotalCountAddsNoStatementOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var post, document uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,published_at,published_by)
	 SELECT create_entity_with_profile('post',$1,'total-post','Total post',NULL,NULL,$2),'text',now(),$2 RETURNING id`, f.first, f.admin).Scan(&post))
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT $1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,'total-memo','Total memo',p_created_by=>$2,p_doc_type=>'richtext'),'richtext','standalone' RETURNING id`,
		f.first, f.admin).Scan(&document))
	for _, subject := range []uuid.UUID{f.first, post, document} {
		_, err := f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id) VALUES('seen',$1,$2,$3,$4)`, f.admin, subject, f.first, f.space)
		require.NoError(t, err)
	}
	counted := activityTotalHandler(t, f)
	for _, shape := range []struct{ name, nodes string }{
		{"actor and space", `edges{node{id actor{id} space{id} subject{id}}}`},
		{"mixed Document and Post", `edges{node{id subject{id ... on Post{about{displayName}} ... on Document{docType memo: about{displayName}}}}}`},
	} {
		t.Run(shape.name, func(t *testing.T) {
			document := `query{ spaceActivity(space:"` + f.space.String() + `",first:20){` + shape.nodes + ` %s } }`
			counted.call(f.admin, fmt.Sprintf(document, "totalCount"), nil) // warm the connection's codecs
			plain := counted.call(f.admin, fmt.Sprintf(document, ""), nil)
			total := counted.call(f.admin, fmt.Sprintf(document, "totalCount"), nil)
			var page struct{ TotalCount *int }
			require.NoError(t, json.Unmarshal(total.Data["spaceActivity"], &page))
			require.Equal(t, 3, *page.TotalCount)
			require.Positive(t, plain.Extensions.SQLQueries)
			require.Equal(t, plain.Extensions.SQLQueries, total.Extensions.SQLQueries, "the total adds no statement")
			require.LessOrEqual(t, total.Extensions.SQLQueries, 6, "budgets.tsv:76-77 max_sql")
			t.Logf("activity total %s sends=%d", shape.name, total.Extensions.SQLQueries)
		})
	}
}

// A cursor is the whole decoded input. A valid cursor followed by more JSON or by other bytes is refused as
// VALIDATION before any SQL runs.
func TestActivityRejectsTrailingCursorDataOverHTTP(t *testing.T) {
	t.Parallel()
	fixture := newSpaceWritesFixture(t)
	server := activityTotalHandler(t, fixture)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: fixture.admin, Effective: fixture.admin})
	prefix := []byte(`{"t":"2026-12-01T12:00:00Z","r":100}`)
	for name, cursor := range map[string]string{
		"trailing JSON":        base64.RawURLEncoding.EncodeToString(append(append([]byte{}, prefix...), []byte(`{}`)...)),
		"trailing raw garbage": base64.RawURLEncoding.EncodeToString(append(append([]byte{}, prefix...), '!')),
	} {
		t.Run(name, func(t *testing.T) {
			var decoded map[string]any
			raw, err := base64.RawURLEncoding.DecodeString(cursor)
			require.NoError(t, err)
			require.Error(t, json.Unmarshal(raw, &decoded), "the cursor is not one JSON value")
			body, err := json.Marshal(map[string]any{
				"query":     "query($after:String){activity(first:2,after:$after){edges{cursor}}}",
				"variables": map[string]any{"after": cursor},
			})
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			server.handler.ServeHTTP(response, request)
			var result spaceWriteResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.Len(t, result.Errors, 1, response.Body.String())
			require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code)
			require.Empty(t, server.reads.got, "no feed read")
			require.Zero(t, result.Extensions.SQLQueries, "no SQL runs")
		})
	}
}
