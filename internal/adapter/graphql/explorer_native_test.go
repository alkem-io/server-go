package graphql_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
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
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// ExplorerRootSpaces shape under the issued shared About contract.
const explorerNativeQuery = `query ExplorerRootSpaces($first: Int!, $after: String) {
 spaces(filter: {kind: SPACE, depths: [0], status: [ACTIVE]}, first: $first, after: $after) {
  edges {node {id depth status url about {displayName tagline} can {read}}}
  pageInfo {hasNextPage endCursor}
 }
}`

type explorerNativeCard struct {
	ID              uuid.UUID               `json:"id"`
	Handle          string                  `json:"handle"`
	Depth           int                     `json:"depth"`
	Status          string                  `json:"status"`
	URL             *string                 `json:"url"`
	IsContentPublic bool                    `json:"isContentPublic"`
	Parent          *struct{ ID uuid.UUID } `json:"parent"`
	About           struct {
		DisplayName string  `json:"displayName"`
		Tagline     *string `json:"tagline"`
	} `json:"about"`
	Can struct {
		Read *bool `json:"read"`
	} `json:"can"`
}

type explorerNativeResponse struct {
	Extensions struct {
		SQLQueries  int `json:"sqlQueries"`
		SQLControls int `json:"sqlControls"`
	} `json:"extensions"`
	Data *struct {
		Spaces struct {
			Edges []struct {
				Node explorerNativeCard `json:"node"`
			} `json:"edges"`
			PageInfo struct {
				HasNextPage bool    `json:"hasNextPage"`
				EndCursor   *string `json:"endCursor"`
			} `json:"pageInfo"`
			TotalCount *int `json:"totalCount"`
		} `json:"spaces"`
	} `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

type explorerNativeTrace struct {
	postgres.SQLTracer
	queries   atomic.Int64
	cardWalks atomic.Int64
	keyed     atomic.Int64
}

func (trace *explorerNativeTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch pgscope.StatementName(data.SQL) {
	case "ReadSubtreePage":
		trace.queries.Add(1)
	case "ReadSpaceNavigation":
		trace.cardWalks.Add(1)
	case "ReadKeyedFaces":
		trace.keyed.Add(1)
	}
	return trace.SQLTracer.TraceQueryStart(ctx, conn, data)
}

func (trace *explorerNativeTrace) TraceBatchQuery(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	if pgscope.StatementName(data.SQL) == "ReadKeyedFaces" {
		trace.keyed.Add(1)
	}
	trace.SQLTracer.TraceBatchQuery(ctx, conn, data)
}

type explorerNativeFixture struct {
	pool    *pgxpool.Pool
	handler http.Handler
	trace   *explorerNativeTrace
	source  *pgscope.Source
	store   *postgres.Store
	actor   app.ActorContext
	roots   []uuid.UUID
	read    []uuid.UUID
	hidden  uuid.UUID
	public  uuid.UUID
}

// A raw space fixture states its switches, policy and status as entity_fact rows; the
// switches the fixture leaves false are written explicitly, the type defaults come from create_entity_with_profile.
const explorerSpaceFacts = `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT $1,'space',f.key::authz_fact_name,CASE jsonb_typeof(f.value)
  WHEN 'boolean' THEN ROW('boolean',f.value::boolean,NULL,NULL)::authz_scalar
  ELSE ROW('string',NULL,NULL,f.value#>>'{}')::authz_scalar END
 FROM jsonb_each('{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false}'::jsonb||$2::jsonb) f`

// Owner-pool component fixture; restricted LOGIN qualification remains the original full-installer witness.
func newExplorerNativeFixture(t *testing.T) *explorerNativeFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	f := &explorerNativeFixture{pool: pool, trace: &explorerNativeTrace{}}
	handle := "explorer-" + uuid.NewString()
	var actor, account uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('user',platform_id(),$1,'Explorer witness',p_id=>$2,p_created_by=>$2)`,
		handle, uuid.Must(uuid.NewV7())).Scan(&actor))
	_, err = tx.Exec(ctx, `INSERT INTO "user"(id,email,status) VALUES($1,$2,'active')`, actor, handle+"@example.test")
	require.NoError(t, err)
	hostHandle := "explorer-host-" + uuid.NewString()
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Explorer','Host','Explorer host')->>'account_id')::uuid`, hostHandle, hostHandle+"@example.test").Scan(&account))
	for i, policy := range []string{"registered", "closed", "registered", "inherit"} {
		var id uuid.UUID
		name := []string{"Registered first", "Hidden private", "Registered second", "Public face"}[i]
		tagline := []any{nil, "", "Actual tagline", nil}[i]
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('space',platform_id(),$1,$2,$3,NULL,$4)`, "explorer-"+policy+"-"+uuid.NewString(), name, tagline, actor).Scan(&id))
		_, err = tx.Exec(ctx, `INSERT INTO space(id,account_id,pinned,sort_order) VALUES($1,$2,true,-17)`, id, account)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, explorerSpaceFacts, id, `{"parent_rights_policy":"`+policy+`","visibility":"active"}`)
		require.NoError(t, err)
		f.roots = append(f.roots, id)
		switch policy {
		case "registered":
			f.read = append(f.read, id)
		case "closed":
			f.hidden = id
		case "inherit":
			f.public = id
		}
	}
	require.NoError(t, tx.Commit(ctx))
	slices.SortFunc(f.roots, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	slices.SortFunc(f.read, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	f.actor = app.ActorContext{Requester: actor, Effective: actor}
	configuration := pool.Config().Copy()
	configuration.MaxConns = 1
	configuration.ConnConfig.Tracer = f.trace
	configuration.ConnConfig.RuntimeParams["track_functions"] = "all"
	servingPool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(servingPool.Close)
	f.source = pgscope.New(servingPool)
	f.store = registeredStore(t, f.source)
	f.handler = explorerNativeHandler(f.store)
	return f
}

func explorerNativeHandler(store interface {
	app.BootRepository
	app.SubtreeRepository
}) http.Handler {
	svc := &app.Services{Subtree: &app.SubtreeService{Repository: store, Accounts: store}, Boot: &app.BootService{Repository: store}}
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives()})
	return graphadapter.NewServer(executable, true, false)
}

func (f *explorerNativeFixture) request(ctx context.Context, t *testing.T, actor app.ActorContext, first int, after *string, queries int64) explorerNativeResponse {
	t.Helper()
	return f.requestDocument(ctx, t, actor, explorerNativeQuery, map[string]any{"first": first, "after": after}, queries)
}

func (f *explorerNativeFixture) requestDocument(ctx context.Context, t *testing.T, actor app.ActorContext, document string, variables map[string]any, queries int64) explorerNativeResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
	require.NoError(t, err)
	ctx = app.WithActor(ctx, actor)
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	before := f.trace.queries.Load()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	require.Equal(t, queries, f.trace.queries.Load()-before, response.Body.String())
	var result explorerNativeResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func TestSpacesDefaultsToActiveOverHTTP(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	inactive, active := f.read[0], f.read[1]
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inactive')::authz_scalar
 WHERE entity_id=$1 AND fact_id='visibility'`, inactive)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, filter  string
		want, exclude uuid.UUID
	}{
		{"omitted filter", "", active, inactive},
		{"omitted status", ",filter:{depths:[0]}", active, inactive},
		{"empty status", ",filter:{status:[]}", active, inactive},
		{"explicit inactive", ",filter:{status:[INACTIVE]}", inactive, active},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := `{spaces(first:25` + tc.filter + `){edges{node{id handle about{displayName}}}}}`
			result := f.requestDocument(ctx, t, f.actor, query, nil, 1)
			require.Empty(t, result.Errors)
			require.NotNil(t, result.Data)
			cards := make(map[uuid.UUID]explorerNativeCard)
			for _, edge := range result.Data.Spaces.Edges {
				cards[edge.Node.ID] = edge.Node
			}
			require.NotContains(t, cards, tc.exclude)
			require.NotEmpty(t, cards[tc.want].Handle)
			require.NotEmpty(t, cards[tc.want].About.DisplayName)
		})
	}
}

func TestExplorerPublicPrivacyFilterOverHTTP(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inherit')::authz_scalar
 WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, f.read[0])
	require.NoError(t, err)
	const document = `query($filter:SpaceFilter,$after:String,$first:Int!){
 spaces(filter:$filter,first:$first,after:$after){
  edges{node{id isContentPublic can{read}}} pageInfo{hasNextPage endCursor} totalCount
 }}`
	for _, cohort := range []struct {
		name, role string
		actor      app.ActorContext
	}{
		{"anonymous", "", app.ActorContext{Anonymous: true}},
		{"stranger", "", f.actor},
		{"member", "member", f.actor},
		{"platform-admin", "content-full-access", f.actor},
	} {
		t.Run(cohort.name, func(t *testing.T) {
			actor := cohort.actor
			if cohort.role != "" {
				resource := f.hidden
				if cohort.name == "platform-admin" {
					resource = entity.PlatformID
				}
				tx, err := f.pool.Begin(ctx)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
				_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, actor.Effective.String())
				require.NoError(t, err)
				_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3)`, actor.Effective, resource, cohort.role)
				require.NoError(t, err)
				require.NoError(t, tx.Commit(ctx))
			}
			filter := map[string]any{"public": true, "depths": []int{0}, "status": []string{"ACTIVE"}}
			page := f.requestDocument(ctx, t, actor, document, map[string]any{"filter": filter, "first": 1}, 1)
			require.Empty(t, page.Errors)
			require.True(t, page.Data.Spaces.PageInfo.HasNextPage)
			require.Len(t, page.Data.Spaces.Edges, 1)
			require.Equal(t, f.read[0], page.Data.Spaces.Edges[0].Node.ID)
			require.True(t, page.Data.Spaces.Edges[0].Node.IsContentPublic)
			if cohort.name == "platform-admin" {
				require.NotNil(t, page.Data.Spaces.TotalCount)
				require.Equal(t, 2, *page.Data.Spaces.TotalCount)
			} else {
				require.Nil(t, page.Data.Spaces.TotalCount)
			}

			variables := map[string]any{"filter": filter, "first": 1, "after": page.Data.Spaces.PageInfo.EndCursor}
			next := f.requestDocument(ctx, t, actor, document, variables, 1)
			require.Empty(t, next.Errors)
			require.False(t, next.Data.Spaces.PageInfo.HasNextPage)
			require.Len(t, next.Data.Spaces.Edges, 1)
			require.Equal(t, f.public, next.Data.Spaces.Edges[0].Node.ID)
			require.True(t, next.Data.Spaces.Edges[0].Node.IsContentPublic)

			filter["public"] = false
			refused := f.requestDocument(ctx, t, actor, document, variables, 0)
			require.Len(t, refused.Errors, 1)
			require.Equal(t, "VALIDATION", refused.Errors[0].Extensions.Code)

			nonpublic := f.requestDocument(ctx, t, actor, document, map[string]any{"filter": map[string]any{"public": false}, "first": 10}, 1)
			require.Empty(t, nonpublic.Errors)
			require.Len(t, nonpublic.Data.Spaces.Edges, 2)
			for i, id := range []uuid.UUID{f.hidden, f.read[1]} {
				card := nonpublic.Data.Spaces.Edges[i].Node
				require.Equal(t, id, card.ID)
				require.False(t, card.IsContentPublic)
				require.NotNil(t, card.Can.Read)
				require.Equal(t, !actor.Anonymous && (id != f.hidden || cohort.role != ""), *card.Can.Read)
			}
		})
	}
}

func TestExplorerNativeCallerPagingAndHydration(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	// promoted roots first, then by creation (legacy 29f3090c8 space.service.ts:764-785); the cursors page in that order
	promoted := f.roots[len(f.roots)-1]
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'space','promote',ROW('boolean',true,NULL,NULL)::authz_scalar) ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, promoted)
	require.NoError(t, err)
	order := append([]uuid.UUID{promoted}, f.roots[:len(f.roots)-1]...)
	var after *string
	for i, id := range order {
		page := f.request(t.Context(), t, f.actor, 1, after, 1)
		require.Empty(t, page.Errors)
		require.NotNil(t, page.Data)
		require.Len(t, page.Data.Spaces.Edges, 1)
		require.Equal(t, i < len(order)-1, page.Data.Spaces.PageInfo.HasNextPage)
		require.NotEmpty(t, page.Data.Spaces.PageInfo.EndCursor)
		after = page.Data.Spaces.PageInfo.EndCursor
		card := page.Data.Spaces.Edges[0].Node
		require.Equal(t, id, card.ID)
		require.NotNil(t, card.Can.Read)
		require.Equal(t, id == f.public || slices.Contains(f.read, id), *card.Can.Read)
		var name, handle string
		var tagline *string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.display_name,e.handle,p.tagline FROM entity e JOIN profile p ON p.entity_id=e.id WHERE e.id=$1`, card.ID).Scan(&name, &handle, &tagline))
		require.Equal(t, name, card.About.DisplayName)
		require.Equal(t, tagline, card.About.Tagline)
		require.NotNil(t, card.URL)
		require.Equal(t, "/"+handle, *card.URL)
		require.Zero(t, card.Depth)
		require.Equal(t, "ACTIVE", card.Status)
	}
	anonymous := f.request(t.Context(), t, app.ActorContext{Anonymous: true}, 10, nil, 1)
	require.Empty(t, anonymous.Errors)
	require.NotNil(t, anonymous.Data)
	require.Len(t, anonymous.Data.Spaces.Edges, len(order))
	for i, edge := range anonymous.Data.Spaces.Edges {
		require.Equal(t, order[i], edge.Node.ID)
		require.NotNil(t, edge.Node.Can.Read)
		require.Equal(t, edge.Node.ID == f.public, *edge.Node.Can.Read)
	}
}

// The default order pages promoted roots first, then the oldest (legacy 29f3090c8
// space.service.ts:764-785); NEWEST pages the newest first with no promoted group (legacy 77fb57b60
// platform.admin.service.ts:49-62). A cursor continues only its own order; NEWEST orders the top level only.
func TestSpacesOrderOverHTTP(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx, r := t.Context(), f.roots
	for day, id := range []uuid.UUID{r[1], r[3], r[0], r[2]} { // creation order apart from id order
		_, err := f.pool.Exec(ctx, `UPDATE entity SET created_at='2026-01-01'::timestamptz+$2*interval '1 day' WHERE id=$1`, id, day)
		require.NoError(t, err)
	}
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'space','promote',ROW('boolean',true,NULL,NULL)::authz_scalar) ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, r[3])
	require.NoError(t, err)
	const document = `query($order: SpaceOrder, $after: String) {
 spaces(filter: {depths: [0], status: [ACTIVE]}, order: $order, first: 1, after: $after) {edges {node {id}} pageInfo {hasNextPage endCursor}}
}`
	var newest *string
	for _, tc := range []struct {
		order string
		want  []uuid.UUID
	}{{"", []uuid.UUID{r[3], r[1], r[0], r[2]}}, {"NEWEST", []uuid.UUID{r[2], r[0], r[3], r[1]}}} {
		var after *string
		for i, id := range tc.want {
			variables := map[string]any{"after": after}
			if tc.order != "" {
				variables["order"] = tc.order
			}
			page := f.requestDocument(ctx, t, f.actor, document, variables, 1)
			require.Empty(t, page.Errors)
			require.Len(t, page.Data.Spaces.Edges, 1)
			require.Equal(t, id, page.Data.Spaces.Edges[0].Node.ID, "%s page %d", tc.order, i)
			require.Equal(t, i < len(tc.want)-1, page.Data.Spaces.PageInfo.HasNextPage)
			after = page.Data.Spaces.PageInfo.EndCursor
		}
		newest = after
	}
	for _, refused := range []explorerNativeResponse{
		f.requestDocument(ctx, t, f.actor, document, map[string]any{"after": newest}, 0),
		f.requestDocument(ctx, t, f.actor, `{spaces(filter: {parent: "`+r[0].String()+`"}, order: NEWEST) {edges {node {id}}}}`, nil, 0),
	} {
		require.Len(t, refused.Errors, 1)
		require.Equal(t, "VALIDATION", refused.Errors[0].Extensions.Code)
	}
}

func TestExplorerMemberChildrenOverHTTP(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.actor.Effective.String())
	require.NoError(t, err)
	createChild := func(parent uuid.UUID, name, policy string, pinned bool, order int32, settings string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('space',$1,$2,$3,p_created_by=>$4)`,
			parent, "explorer-child-"+uuid.NewString(), name, f.actor.Effective).Scan(&id))
		_, err := tx.Exec(ctx, `INSERT INTO space(id,pinned,sort_order,settings) VALUES($1,$2,$3,$4)`, id, pinned, order, settings)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, explorerSpaceFacts, id, `{"parent_rights_policy":"`+policy+`"}`)
		require.NoError(t, err)
		return id
	}
	alpha := createChild(f.public, "Alphabetical child", "inherit", false, 1, "{}")
	pinned := createChild(f.public, "Pinned child", "inherit", true, 999, "{}")
	hidden := createChild(f.public, "Hidden private child", "closed", false, 0, "{}")
	custom := createChild(f.public, "Custom anchor", "inherit", true, 0, `{"sort_mode":"custom"}`)
	levelTwo := createChild(custom, "Level two anchor", "inherit", false, -10, "{}")
	later := createChild(custom, "AAA pinned later", "inherit", true, 30, "{}")
	earlier := createChild(custom, "ZZZ unpinned earlier", "inherit", false, 20, "{}")
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,id,'member' FROM unnest($2::uuid[]) id`, f.actor.Effective, []uuid.UUID{f.public, custom, levelTwo})
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	const document = `query($filter:SpaceFilter,$after:String,$first:Int!){
 spaces(filter:$filter,first:$first,after:$after){
  edges{node{id depth can{read}}} pageInfo{hasNextPage endCursor}
 }}`
	request := func(actor app.ActorContext, filter map[string]any, first int, after *string, queries int64) explorerNativeResponse {
		return f.requestDocument(ctx, t, actor, document, map[string]any{"filter": filter, "first": first, "after": after}, queries)
	}
	ids := func(r explorerNativeResponse) []uuid.UUID {
		require.Empty(t, r.Errors)
		require.NotNil(t, r.Data)
		out := make([]uuid.UUID, 0, len(r.Data.Spaces.Edges))
		for _, edge := range r.Data.Spaces.Edges {
			require.NotNil(t, edge.Node.Can.Read)
			require.True(t, *edge.Node.Can.Read)
			out = append(out, edge.Node.ID)
			if edge.Node.ID == levelTwo {
				require.Equal(t, 2, edge.Node.Depth)
			}
		}
		return out
	}

	anchorFilter := map[string]any{"membership": true}
	filter := map[string]any{"membership": true, "includeChildren": true}
	require.Equal(t, []uuid.UUID{f.public, custom, levelTwo}, ids(request(f.actor, anchorFilter, 500, nil, 1)))
	require.Empty(t, ids(request(app.ActorContext{Anonymous: true}, filter, 500, nil, 1)))
	want := []uuid.UUID{f.public, pinned, alpha, custom, earlier, later, levelTwo}
	require.Equal(t, want, ids(request(f.actor, filter, 500, nil, 1)))

	first := request(f.actor, filter, 2, nil, 1)
	require.Equal(t, want[:2], ids(first))
	require.True(t, first.Data.Spaces.PageInfo.HasNextPage)
	after := first.Data.Spaces.PageInfo.EndCursor
	for start := 2; start < len(want); start += 2 {
		page := request(f.actor, filter, 2, after, 1)
		require.Equal(t, want[start:min(start+2, len(want))], ids(page))
		require.Equal(t, start+2 < len(want), page.Data.Spaces.PageInfo.HasNextPage)
		after = page.Data.Spaces.PageInfo.EndCursor
	}
	refused := request(f.actor, anchorFilter, 2, first.Data.Spaces.PageInfo.EndCursor, 0)
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "VALIDATION", refused.Errors[0].Extensions.Code)
	for _, includeChildren := range []bool{false, true} {
		mixedFilter := map[string]any{"membership": true, "parent": f.public, "includeChildren": includeChildren}
		invalid := request(f.actor, mixedFilter, 2, nil, 0)
		require.Nil(t, invalid.Data)
		require.Len(t, invalid.Errors, 1)
		require.Equal(t, "VALIDATION", invalid.Errors[0].Extensions.Code)
		require.Equal(t, "filter.parent cannot be used when filter.membership is true", invalid.Errors[0].Message)
	}

	grant, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = grant.Rollback(context.WithoutCancel(ctx)) })
	_, err = grant.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.actor.Effective.String())
	require.NoError(t, err)
	_, err = grant.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access')`, f.actor.Effective)
	require.NoError(t, err)
	require.NoError(t, grant.Commit(ctx))
	// The platform admin sees the now-readable child while the anchors remain this viewer's own.
	require.Equal(t, []uuid.UUID{f.public, pinned, alpha, hidden, custom, earlier, later, levelTwo},
		ids(request(f.actor, filter, 500, nil, 1)))
}

func TestExplorerAccountSpacesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })

	var account, otherAccount uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT account_id FROM space WHERE id=$1`, f.public).Scan(&account))
	handle := "other-account-" + uuid.NewString()
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Other','Host','Other host')->>'account_id')::uuid`,
		handle, handle+"@example.test").Scan(&otherAccount))
	create := func(parent uuid.UUID, host *uuid.UUID, facts string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('space',$1,$2,'Candidate',p_created_by=>$3)`,
			parent, "account-space-"+uuid.NewString(), f.actor.Effective).Scan(&id))
		_, err := tx.Exec(ctx, `INSERT INTO space(id,account_id) VALUES($1,$2)`, id, host)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, explorerSpaceFacts, id, facts)
		require.NoError(t, err)
		return id
	}
	child := create(f.public, nil, `{"parent_rights_policy":"inherit"}`)
	grandchild := create(child, nil, `{"parent_rights_policy":"inherit"}`)
	otherRoot := create(entity.PlatformID, &otherAccount, `{"parent_rights_policy":"inherit","visibility":"active"}`)
	// The account belongs to a different user. The editor has authority only on the chosen L1.
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES
 ($1,$2,'member'),($1,$3,'member'),($1,$3,'admin')`, f.actor.Effective, f.public, child)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	const query = `query($account:UUID!,$first:Int!,$after:String) {
 spaces(filter:{account:$account},first:$first,after:$after) {
  edges { node { id depth can { read } parent { id } } }
  pageInfo { hasNextPage endCursor }
 }
}`
	request := func(actor app.ActorContext, owner uuid.UUID, first int, after *string, reads int64) explorerNativeResponse {
		return f.requestDocument(ctx, t, actor, query, map[string]any{"account": owner, "first": first, "after": after}, reads)
	}
	ids := func(page explorerNativeResponse) []uuid.UUID {
		require.Empty(t, page.Errors)
		require.NotNil(t, page.Data)
		result := make([]uuid.UUID, 0, len(page.Data.Spaces.Edges))
		for _, edge := range page.Data.Spaces.Edges {
			n := edge.Node
			require.NotNil(t, n.Can.Read)
			require.True(t, *n.Can.Read)
			if n.ID == grandchild {
				require.Equal(t, 2, n.Depth)
				require.NotNil(t, n.Parent)
				require.Equal(t, child, n.Parent.ID)
			}
			result = append(result, n.ID)
		}
		return result
	}
	first := request(f.actor, account, 3, nil, 1)
	require.ElementsMatch(t, []uuid.UUID{f.read[0], f.read[1], f.public}, ids(first))
	require.True(t, first.Data.Spaces.PageInfo.HasNextPage)
	next := request(f.actor, account, 3, first.Data.Spaces.PageInfo.EndCursor, 1)
	require.ElementsMatch(t, []uuid.UUID{child, grandchild}, ids(next))
	require.False(t, next.Data.Spaces.PageInfo.HasNextPage)
	require.Equal(t, append(ids(first), ids(next)...), ids(request(f.actor, account, 500, nil, 1)))
	require.Equal(t, []uuid.UUID{otherRoot}, ids(request(f.actor, otherAccount, 3, nil, 1)))
	refused := request(f.actor, otherAccount, 3, first.Data.Spaces.PageInfo.EndCursor, 0)
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "VALIDATION", refused.Errors[0].Extensions.Code)
	// The registered roots' READ_META faces cannot enter an anonymous account list.
	anon := request(app.ActorContext{Anonymous: true}, account, 500, nil, 1)
	require.ElementsMatch(t, []uuid.UUID{f.public, child, grandchild}, ids(anon))

	t.Run("delegated editor uses the host space", func(t *testing.T) {
		const document = `query NativeAccountSpaceCandidates($host:UUID!,$first:Int!,$after:String) {
 spaces(filter:{accountOf:$host},first:$first,after:$after) {
  edges { node { id depth can { read } parent { id } } }
  pageInfo { hasNextPage endCursor }
 }
}`
		picker := func(actor app.ActorContext, host uuid.UUID, after *string, reads int64) explorerNativeResponse {
			return f.requestDocument(ctx, t, actor, document, map[string]any{"host": host, "first": 3, "after": after}, reads)
		}
		page := picker(f.actor, child, nil, 1)
		require.True(t, page.Data.Spaces.PageInfo.HasNextPage)
		require.Equal(t, ids(first), ids(page))
		cursor := page.Data.Spaces.PageInfo.EndCursor
		require.Equal(t, ids(next), ids(picker(f.actor, child, cursor, 1)))
		for _, denied := range []explorerNativeResponse{
			picker(f.actor, otherRoot, nil, 1),
			picker(f.actor, uuid.New(), nil, 1),
			picker(app.ActorContext{Anonymous: true}, child, nil, 1),
		} {
			require.Len(t, denied.Errors, 1)
			require.Equal(t, "FORBIDDEN", denied.Errors[0].Extensions.Code)
		}
		wrongHost := picker(f.actor, otherRoot, cursor, 0)
		require.Len(t, wrongHost.Errors, 1)
		require.Equal(t, "VALIDATION", wrongHost.Errors[0].Extensions.Code)
	})
}

func TestExplorerNativeCallerRevalidatesAnchor(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	anchor := f.roots[0]
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'registered')::authz_scalar WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, anchor)
	require.NoError(t, err)
	first := f.request(t.Context(), t, f.actor, 1, nil, 1)
	require.Empty(t, first.Errors)
	require.NotNil(t, first.Data)
	require.True(t, *first.Data.Spaces.Edges[0].Node.Can.Read)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'closed')::authz_scalar WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, anchor)
	require.NoError(t, err)
	private := f.request(t.Context(), t, f.actor, 1, nil, 1)
	require.Empty(t, private.Errors)
	require.NotNil(t, private.Data)
	require.Equal(t, anchor, private.Data.Spaces.Edges[0].Node.ID)
	require.False(t, *private.Data.Spaces.Edges[0].Node.Can.Read)
	retained := f.request(t.Context(), t, f.actor, 1, first.Data.Spaces.PageInfo.EndCursor, 1)
	require.Empty(t, retained.Errors)
	require.NotNil(t, retained.Data)
	require.Equal(t, f.roots[1], retained.Data.Spaces.Edges[0].Node.ID)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar WHERE entity_id=$1 AND fact_id='visibility'`, anchor)
	require.NoError(t, err)
	revoked := f.request(t.Context(), t, f.actor, 1, first.Data.Spaces.PageInfo.EndCursor, 1)
	require.Nil(t, revoked.Data)
	require.Len(t, revoked.Errors, 1)
	require.Equal(t, "VALIDATION", revoked.Errors[0].Extensions.Code)
	raw, err := base64.RawURLEncoding.DecodeString(*first.Data.Spaces.PageInfo.EndCursor)
	require.NoError(t, err)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal(raw, &envelope))
	envelope["id"] = uuid.New()
	raw, err = json.Marshal(envelope)
	require.NoError(t, err)
	token := base64.RawURLEncoding.EncodeToString(raw)
	unknown := f.request(t.Context(), t, f.actor, 1, &token, 1)
	require.Nil(t, unknown.Data)
	require.Equal(t, revoked.Errors, unknown.Errors)
	wrongActor := f.request(t.Context(), t, app.ActorContext{Anonymous: true}, 1, first.Data.Spaces.PageInfo.EndCursor, 0)
	require.Nil(t, wrongActor.Data)
	require.Equal(t, revoked.Errors, wrongActor.Errors)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'active')::authz_scalar WHERE entity_id=$1 AND fact_id='visibility'`, anchor)
	require.NoError(t, err)
	restored := f.request(t.Context(), t, f.actor, 1, first.Data.Spaces.PageInfo.EndCursor, 1)
	require.Empty(t, restored.Errors)
	require.NotNil(t, restored.Data)
	require.Len(t, restored.Data.Spaces.Edges, 1)
	require.Equal(t, f.roots[1], restored.Data.Spaces.Edges[0].Node.ID)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar WHERE entity_id=ANY($1::uuid[]) AND fact_id='visibility'`, f.roots)
	require.NoError(t, err)
	empty := f.request(t.Context(), t, f.actor, 10, nil, 1)
	require.Empty(t, empty.Errors)
	require.NotNil(t, empty.Data)
	require.Empty(t, empty.Data.Spaces.Edges)
	require.False(t, empty.Data.Spaces.PageInfo.HasNextPage)
	require.Nil(t, empty.Data.Spaces.PageInfo.EndCursor)
}

func TestExplorerNativeCanonicalPlatformRoles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role    string
		support bool
		read    bool
	}{
		{role: "content-full-access", read: true},
		{role: "spaces-reader", read: true},
		{role: "resource-admin", read: true},
		{role: "support", support: true, read: true},
		{role: "support"},
		{role: "license-manager"},
	} {
		name := tc.role
		if tc.support {
			name += " enabled"
		}
		t.Run(name, func(t *testing.T) {
			f := newExplorerNativeFixture(t)
			before := f.request(t.Context(), t, f.actor, 10, nil, 1)
			require.Empty(t, before.Errors)
			require.NotNil(t, before.Data)
			require.Len(t, before.Data.Spaces.Edges, len(f.roots))
			for i, edge := range before.Data.Spaces.Edges {
				require.Equal(t, f.roots[i], edge.Node.ID)
				require.NotNil(t, edge.Node.Can.Read)
				require.Equal(t, edge.Node.ID == f.public || slices.Contains(f.read, edge.Node.ID), *edge.Node.Can.Read)
			}
			tx, err := f.pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.actor.Effective.String())
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),$2)`, f.actor.Effective, tc.role)
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('boolean',$2::boolean,NULL,NULL)::authz_scalar WHERE entity_id=$1 AND fact_id='allow_platform_support_as_admin'`, f.hidden, tc.support)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(t.Context()))
			after := f.request(t.Context(), t, f.actor, 10, nil, 1)
			require.Empty(t, after.Errors)
			require.NotNil(t, after.Data)
			require.Len(t, after.Data.Spaces.Edges, len(f.roots))
			for i, edge := range after.Data.Spaces.Edges {
				require.Equal(t, f.roots[i], edge.Node.ID)
				require.NotNil(t, edge.Node.Can.Read)
				require.Equal(t, edge.Node.ID != f.hidden || tc.read, *edge.Node.Can.Read)
			}
		})
	}
}

func TestExplorerNativeCallerOneEvaluation(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := app.WithActor(t.Context(), f.actor)
	err := f.source.Read(ctx, 0, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, view *pgscope.View) error {
		f.handler = explorerNativeHandler(f.store.BindView(view))
		result := f.request(ctx, t, f.actor, 10, nil, 1)
		require.Empty(t, result.Errors)
		require.NotNil(t, result.Data)
		require.Len(t, result.Data.Spaces.Edges, len(f.roots))
		var calls int64
		err := view.QueryRow(ctx, `SELECT COALESCE(sum(s.calls),0)::bigint
 FROM pg_stat_xact_user_functions s JOIN pg_proc p ON p.oid=s.funcid
 WHERE p.prosrc='authz_native_check' AND p.probin='$libdir/algebra_native_v01'`).Scan(&calls)
		require.NoError(t, err)
		require.Equal(t, int64(1), calls)
		return nil
	})
	require.NoError(t, err)
}

// A subspace list under a hidden or unknown parent decides nothing below it: the parent's READ alone, for an
// ordinary caller and for a holder of the platform listing privilege who does not READ the parent; under a readable
// parent the same count shows the parent's call and one chunk.
func TestExplorerSubspacesHiddenParentDecidesNoChild(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, parent := range []uuid.UUID{f.hidden, f.hidden, f.hidden, f.public, f.public, f.public} {
		var child uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('space',$1,$2,'Child',NULL,NULL,$3)`,
			parent, "explorer-child-"+uuid.NewString(), f.actor.Effective).Scan(&child))
		_, err = tx.Exec(ctx, `INSERT INTO space(id) VALUES($1)`, child)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, explorerSpaceFacts, child, `{"parent_rights_policy":"inherit"}`)
		require.NoError(t, err)
	}
	var holder uuid.UUID
	handle := "explorer-holder-" + uuid.NewString()
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Explorer','Holder','Explorer holder')->>'user_id')::uuid`,
		handle, handle+"@example.test").Scan(&holder))
	require.NoError(t, tx.Commit(ctx))
	grant, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = grant.Rollback(context.WithoutCancel(ctx)) }()
	for _, statement := range []string{`SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true)`,
		`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`} {
		_, err = grant.Exec(ctx, statement, holder)
		require.NoError(t, err, statement)
	}
	require.NoError(t, grant.Commit(ctx))
	for _, actor := range []app.ActorContext{f.actor, {Requester: holder, Effective: holder}} {
		document := `query($root:UUID!){spaces(filter:{parent:$root},first:20){edges{node{id}} pageInfo{hasNextPage}}}`
		if actor.Effective == holder {
			document = `query($root:UUID!){spaces(filter:{parent:$root,kind:SPACE},first:20){edges{node{id}} pageInfo{hasNextPage}}}`
		}
		for parent, want := range map[uuid.UUID]struct{ checks, edges int }{f.hidden: {1, 0}, uuid.New(): {0, 0}, f.public: {2, 3}} {
			err := f.source.Read(app.WithActor(ctx, actor), 0, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, view *pgscope.View) error {
				if actor.Effective == holder {
					var lists, reads bool
					require.NoError(t, view.QueryRow(ctx, `SELECT bool_or(allowed) FILTER (WHERE privilege='PLATFORM_LIST_SPACES'),
 bool_or(allowed) FILTER (WHERE privilege='READ') FROM authz_evaluate(ARRAY[ROW(platform_id(),'PLATFORM_LIST_SPACES')::authz_demand,
 ROW($1::uuid,'READ')::authz_demand],false)`, f.hidden).Scan(&lists, &reads))
					require.True(t, lists, "the holder holds the platform listing privilege")
					require.False(t, reads, "and does not READ the hidden parent")
				}
				var before int64
				count := `SELECT COALESCE(sum(s.calls),0)::bigint FROM pg_stat_xact_user_functions s JOIN pg_proc p ON p.oid=s.funcid
 WHERE p.prosrc='authz_native_check' AND p.probin='$libdir/algebra_native_v01'`
				require.NoError(t, view.QueryRow(ctx, count).Scan(&before))
				body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"root": parent}})
				require.NoError(t, err)
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				middleware.RequestID(zaptest.NewLogger(t), explorerNativeHandler(f.store.BindView(view))).ServeHTTP(response, request)
				var result struct {
					Data struct {
						Spaces struct{ Edges []json.RawMessage }
					}
					Errors []json.RawMessage
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
				require.Empty(t, result.Errors, response.Body.String())
				require.Len(t, result.Data.Spaces.Edges, want.edges)
				var after int64
				require.NoError(t, view.QueryRow(ctx, count).Scan(&after))
				require.Equal(t, int64(want.checks), after-before, "the parent's READ alone, then one chunk only under a readable parent")
				return nil
			})
			require.NoError(t, err)
		}
	}
}

type explorerGeneralPage struct{ *postgres.Store }

func (s explorerGeneralPage) ReadSubtreePage(ctx context.Context, query app.SubtreeQuery, after *uuid.UUID, order *string, first int) (*app.SubtreeListing, error) {
	query.Viewer = true // The nonzero root keeps this on the general page statement.
	return s.Store.ReadSubtreePage(ctx, query, after, order, first)
}

func TestExplorerTreeCardWalkMatchesGeneralPage(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	for _, parent := range []uuid.UUID{f.public, f.hidden} {
		var child uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('space',$1,$2,'Explorer child',NULL,NULL,$3)`,
			parent, "explorer-card-child", f.actor.Effective).Scan(&child))
		_, err := f.pool.Exec(ctx, `INSERT INTO space(id) VALUES($1)`, child)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, explorerSpaceFacts, child, `{"parent_rights_policy":"inherit"}`)
		require.NoError(t, err)
	}
	general := explorerNativeHandler(explorerGeneralPage{f.store})
	const document = `query ExplorerSpaceTree($platform:UUID!,$after:String){
	 subtree(root:$platform,maxDepth:2,types:["space"],stopAt:["template"],first:2,after:$after){
	  edges{node{id ... on Space{depth parent{id} url status isContentPublic tags
	   about{displayName tagline avatar:facets(namespace:"profile",names:["avatar"]){namespace name value}
	    card:facets(namespace:"profile",names:["card"]){namespace name value}}
	   leads{id actorType about{displayName avatar:facets(namespace:"profile",names:["avatar"]){namespace name value}}}}}}
	  pageInfo{hasNextPage endCursor}
	 }}`
	for _, actor := range []app.ActorContext{f.actor, {Anonymous: true}} {
		var after *string
		for range 2 {
			// Compare with identical variables and cursor scope on both read paths.
			request := func(handler http.Handler) json.RawMessage {
				body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"platform": entity.PlatformID, "after": after}})
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				var result struct {
					Data   json.RawMessage
					Errors []json.RawMessage
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
				require.Empty(t, result.Errors)
				return result.Data
			}
			before := f.trace.cardWalks.Load()
			got := request(f.handler)
			require.Equal(t, before+1, f.trace.cardWalks.Load(), "the Explorer reads cards through the compact walk")
			require.JSONEq(t, string(request(general)), string(got))
			var page struct {
				Subtree struct{ PageInfo struct{ EndCursor *string } }
			}
			require.NoError(t, json.Unmarshal(got, &page))
			require.NotNil(t, page.Subtree.PageInfo.EndCursor)
			after = page.Subtree.PageInfo.EndCursor
		}
	}
}

func TestExplorerRootTextCardBudget(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	for range 301 {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), `WITH root AS (
 SELECT create_entity_with_profile('space',platform_id(),$1,'Page500 root','Actual root tagline',NULL,$2) AS id
) INSERT INTO space(id,account_id,pinned,sort_order)
 SELECT root.id,s.account_id,true,-17
 FROM root CROSS JOIN space s WHERE s.id=$3 RETURNING space.id`, "page500-"+uuid.NewString(), f.actor.Effective, f.roots[0]).Scan(&id))
		_, err = tx.Exec(t.Context(), explorerSpaceFacts, id, `{"parent_rights_policy":"registered","visibility":"active"}`)
		require.NoError(t, err)
		f.roots, f.read = append(f.roots, id), append(f.read, id)
	}
	require.NoError(t, tx.Commit(t.Context()))
	slices.SortFunc(f.roots, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	require.Len(t, f.roots, 305)
	maxSQL := testkit.Budget(t, explorerNativeQuery).MaxSQL
	for _, tc := range []struct {
		name  string
		actor app.ActorContext
	}{
		{"anonymous", app.ActorContext{Anonymous: true}},
		{"member", f.actor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(middleware.RequestID(zaptest.NewLogger(t), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), tc.actor)))
			})))
			t.Cleanup(server.Close)
			payload, err := json.Marshal(map[string]any{"query": explorerNativeQuery, "variables": map[string]any{"first": 500, "after": nil}})
			require.NoError(t, err)
			// Once cold and once warm: the SQL count is the assertion here and the wall time is only logged, so the
			// 55 samples of a latency budget proved nothing more.
			for range 2 {
				start := time.Now()
				response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(payload))
				require.NoError(t, err)
				var result explorerNativeResponse
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.NoError(t, response.Body.Close())
				elapsed := time.Since(start)
				require.Empty(t, result.Errors)
				require.NotNil(t, result.Data)
				require.Len(t, result.Data.Spaces.Edges, 305)
				require.False(t, result.Data.Spaces.PageInfo.HasNextPage)
				for i, edge := range result.Data.Spaces.Edges {
					require.Equal(t, f.roots[i], edge.Node.ID)
					require.NotNil(t, edge.Node.Can.Read)
					require.Equal(t, edge.Node.ID == f.public || tc.name == "member" && slices.Contains(f.read, edge.Node.ID), *edge.Node.Can.Read)
				}
				require.Positive(t, result.Extensions.SQLQueries)
				require.LessOrEqual(t, result.Extensions.SQLQueries, maxSQL)
				t.Logf("PAGE500 synthetic diagnostic context=%s cards=%d sql=%d controls=%d elapsed_ns=%d", tc.name, len(result.Data.Spaces.Edges), result.Extensions.SQLQueries, result.Extensions.SQLControls, elapsed.Nanoseconds())
			}
		})
	}
}

func TestExplorerNativeRoleLookupDoesNotScaleWithHeldCredentials(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := app.WithActor(t.Context(), f.actor)
	resources := make([]uuid.UUID, 301)
	resources[0] = f.public
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for i := 1; i < len(resources); i++ {
		require.NoError(t, tx.QueryRow(ctx, `WITH child AS (
 SELECT create_entity_with_profile('space',$1,$2,'Credential scaling child',NULL,NULL,$3) AS id
) INSERT INTO space(id,account_id,pinned,sort_order)
 SELECT child.id,NULL::uuid,false,0
 FROM child CROSS JOIN space s WHERE s.id=$1 RETURNING space.id`, f.public, "credential-scaling-"+uuid.NewString(), f.actor.Effective).Scan(&resources[i]))
		_, err = tx.Exec(ctx, explorerSpaceFacts, resources[i], `{"parent_rights_policy":"closed"}`)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit(ctx))
	granted := 0
	measure := func(held int) ([2]int64, explorerNativeResponse) {
		tx, err := f.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.actor.Effective.String())
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT $1,resource,'member' FROM unnest($2::uuid[]) resource`, f.actor.Effective, resources[granted:held])
		require.NoError(t, err)
		require.NoError(t, tx.Commit(ctx))
		granted = held
		var actual int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE actor_id=$1`, f.actor.Effective).Scan(&actual))
		require.Equal(t, held, actual)
		var lookups [2]int64
		var response explorerNativeResponse
		err = f.source.Read(ctx, 0, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, view *pgscope.View) error {
			// Role policy lookups and held credential rows: the native kernel reads both from inside its one C call.
			readLookups := func() ([2]int64, error) {
				var value [2]int64
				err := view.QueryRow(ctx, `SELECT
 COALESCE(sum(seq_scan+COALESCE(idx_scan,0)) FILTER(WHERE relname='credential_allowed_role'),0)::bigint,
 COALESCE(sum(seq_tup_read+COALESCE(idx_tup_fetch,0)) FILTER(WHERE relname='credential'),0)::bigint
 FROM pg_stat_xact_user_tables`).Scan(&value[0], &value[1])
				return value, err
			}
			// Keyed plans whatever the statistics say, so the rows counted are the rows the request asked for.
			if _, err := view.Exec(ctx, `SET LOCAL enable_seqscan=off`); err != nil {
				return err
			}
			f.handler = explorerNativeHandler(f.store.BindView(view))
			// The least of three requests: the first in a session, or after an analyze, also loads the role policy.
			for n := range 3 {
				before, err := readLookups()
				if err != nil {
					return err
				}
				response = f.request(ctx, t, f.actor, 10, nil, 1)
				require.Empty(t, response.Errors)
				require.NotNil(t, response.Data)
				require.Len(t, response.Data.Spaces.Edges, len(f.roots))
				after, err := readLookups()
				if err != nil {
					return err
				}
				for i := range lookups {
					if delta := after[i] - before[i]; n == 0 || delta < lookups[i] {
						lookups[i] = delta
					}
				}
			}
			return nil
		})
		require.NoError(t, err)
		t.Logf("ROLE_LOOKUP held=%d policy lookups/credential rows=%v", actual, lookups)
		return lookups, response
	}
	few, before := measure(3)
	many, after := measure(len(resources))
	require.Equal(t, before.Data.Spaces.Edges, after.Data.Spaces.Edges)
	require.Positive(t, few[0], "the request must be seen looking up role policy")
	require.Positive(t, few[1], "the request must be seen reading held credentials")
	require.Equal(t, few, many, "fixed Explorer request must not repeat role lookup per held credential")
}
