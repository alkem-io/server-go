package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The admin and licensing all-spaces lists: the top level in a status subset
// with each space's host name and its update, delete and archive answers. Licensing's subscriptions are the plans
// root and absent here.
const adminSpacesQuery = `query AdminSpaces($status: [SpaceStatus!]!, $first: Int!, $after: String) {
 spaces(filter: {depths: [0], status: $status}, first: $first, after: $after) {
  edges {node {id handle status url about {displayName} host {about {displayName}} can {read update delete archive}}}
  pageInfo {hasNextPage endCursor}
  totalCount
 }
}`

type adminSpacesResponse struct {
	Extensions struct {
		SQLQueries int `json:"sqlQueries"`
	} `json:"extensions"`
	Data *struct {
		Spaces struct {
			Edges []struct {
				Node struct {
					ID     uuid.UUID `json:"id"`
					Status string    `json:"status"`
					Host   *struct {
						About struct {
							DisplayName string `json:"displayName"`
						} `json:"about"`
					} `json:"host"`
					Can struct {
						Read, Update, Delete, Archive bool
					} `json:"can"`
				} `json:"node"`
			} `json:"edges"`
			PageInfo struct {
				HasNextPage bool `json:"hasNextPage"`
			} `json:"pageInfo"`
			TotalCount *int `json:"totalCount"`
		} `json:"spaces"`
	} `json:"data"`
	Errors []struct {
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

// adminSpaces runs one admin list as the actor and holds it to one page statement within the spaces root's budget.
func (f *explorerNativeFixture) adminSpaces(t *testing.T, actor app.ActorContext, status []string, first int) adminSpacesResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": adminSpacesQuery, "variables": map[string]any{"status": status, "first": first}})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	before := f.trace.queries.Load()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result adminSpacesResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	if len(result.Errors) == 0 {
		require.Equal(t, int64(1), f.trace.queries.Load()-before, "one page statement per list, total included")
		require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, adminSpacesQuery).MaxSQL)
	}
	return result
}

// A PLATFORM_LIST_SPACES holder (content-full-access by implication) gets the exact total of the filtered, admitted set and
// a non-holder null, both in the same one statement; rows come from each caller's own verdict, by the Explorer's rule (a
// face-only root is listed since depths and status are space read_meta_filters); every status subset filters every caller.
func TestSpacesAdminListingTotalHostAndStatusOverHTTP(t *testing.T) {
	t.Parallel()
	f := newExplorerNativeFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	byStatus := map[string]uuid.UUID{}
	for _, status := range []string{"demo", "inactive", "archived"} {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `WITH root AS (
 SELECT create_entity_with_profile('space',platform_id(),$1,'Listed '||$4,NULL,NULL,$2) AS id
) INSERT INTO space(id,account_id,pinned,sort_order) SELECT root.id,s.account_id,true,-17
 FROM root CROSS JOIN space s WHERE s.id=$3 RETURNING space.id`, "admin-"+uuid.NewString(), f.actor.Effective, f.roots[0], status).Scan(&id))
		_, err = tx.Exec(ctx, explorerSpaceFacts, id, `{"parent_rights_policy":"inherit","visibility":"`+status+`"}`)
		require.NoError(t, err)
		byStatus[status] = id
	}
	var hostName string
	require.NoError(t, tx.QueryRow(ctx, `WITH hosted AS (INSERT INTO entity_reference(owner_entity_id,target_entity_id,role)
 SELECT s.id,s.account_id,'host' FROM space s WHERE s.id=ANY($1) RETURNING target_entity_id)
 SELECT DISTINCT p.display_name FROM hosted h JOIN entity a ON a.id=h.target_entity_id JOIN profile p ON p.entity_id=a.parent_id`,
		append(slices.Clone(f.roots), byStatus["demo"], byStatus["inactive"], byStatus["archived"])).Scan(&hostName))
	require.NoError(t, tx.Commit(ctx))
	listed := append(slices.Clone(f.roots), byStatus["demo"], byStatus["inactive"])
	ids := func(result adminSpacesResponse) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(result.Data.Spaces.Edges))
		for _, edge := range result.Data.Spaces.Edges {
			out = append(out, edge.Node.ID)
		}
		slices.SortFunc(out, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		return out
	}
	sorted := func(in []uuid.UUID) []uuid.UUID {
		out := slices.Clone(in)
		slices.SortFunc(out, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		return out
	}
	admin := []string{"ACTIVE", "DEMO", "INACTIVE"}
	licensing := append(slices.Clone(admin), "ARCHIVED")

	// the first list warms the fixture's one connection (it loads the authorization types); the statement counts compare warm
	f.adminSpaces(t, f.actor, admin, 500)
	plain := f.adminSpaces(t, f.actor, admin, 500)
	require.Empty(t, plain.Errors)
	require.Equal(t, sorted(listed), ids(plain))
	require.Nil(t, plain.Data.Spaces.TotalCount, "a non-holder's total stays null")
	for _, edge := range plain.Data.Spaces.Edges {
		require.Equal(t, edge.Node.ID != f.hidden, edge.Node.Can.Read, "the private root is listed at its face only")
		require.False(t, edge.Node.Can.Delete)
		require.NotNil(t, edge.Node.Host)
		require.Equal(t, hostName, edge.Node.Host.About.DisplayName)
	}
	archived := f.adminSpaces(t, f.actor, []string{"ARCHIVED"}, 500)
	require.Empty(t, archived.Errors)
	require.Empty(t, archived.Data.Spaces.Edges, "an archived root is neither read nor faced by a non-holder")
	require.Nil(t, archived.Data.Spaces.TotalCount)
	defaultStatus := f.adminSpaces(t, f.actor, []string{}, 500)
	require.Empty(t, defaultStatus.Errors)
	require.Equal(t, sorted(f.roots), ids(defaultStatus), "an empty status set uses the active roots")

	tx, err = f.pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.actor.Effective.String())
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access')`, f.actor.Effective)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	holder := f.adminSpaces(t, f.actor, admin, 500)
	require.Empty(t, holder.Errors)
	require.Equal(t, sorted(listed), ids(holder))
	require.NotNil(t, holder.Data.Spaces.TotalCount)
	require.Equal(t, len(listed), *holder.Data.Spaces.TotalCount)
	require.Equal(t, plain.Extensions.SQLQueries, holder.Extensions.SQLQueries, "the total costs a holder no statement")
	for _, edge := range holder.Data.Spaces.Edges {
		require.True(t, edge.Node.Can.Read)
		require.True(t, edge.Node.Can.Delete, "content-full-access deletes every top-level space through the verdict")
		require.Equal(t, hostName, edge.Node.Host.About.DisplayName)
	}
	page := f.adminSpaces(t, f.actor, admin, 2)
	require.Empty(t, page.Errors)
	require.Len(t, page.Data.Spaces.Edges, 2)
	require.True(t, page.Data.Spaces.PageInfo.HasNextPage)
	require.Equal(t, len(listed), *page.Data.Spaces.TotalCount, "the total counts the whole filtered set, never the page")
	all := f.adminSpaces(t, f.actor, licensing, 500)
	require.Empty(t, all.Errors)
	require.Equal(t, sorted(append(listed, byStatus["archived"])), ids(all))
	require.Equal(t, len(listed)+1, *all.Data.Spaces.TotalCount)
	for status, want := range map[string]uuid.UUID{"DEMO": byStatus["demo"], "INACTIVE": byStatus["inactive"], "ARCHIVED": byStatus["archived"]} {
		one := f.adminSpaces(t, f.actor, []string{status}, 500)
		require.Empty(t, one.Errors)
		require.Equal(t, []uuid.UUID{want}, ids(one), status)
		require.Equal(t, status, one.Data.Spaces.Edges[0].Node.Status)
		require.Equal(t, 1, *one.Data.Spaces.TotalCount)
	}
}

// The viewer's member spaces (the home dashboard's probe and feed filter): every space the actor holds the
// space type's declared entry role on, at any depth, by creation, each by its own verdict; an expired role lists nothing,
// a visitor holds none, and paging by one equals the whole list, one page statement each.
func TestSpacesMembershipListOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	const document = `query($first:Int!,$after:String){spaces(filter:{membership:true},first:$first,after:$after){edges{node{id about{displayName}}} pageInfo{hasNextPage endCursor}}}`
	list := func(actor app.ActorContext, first int, after *string) (ids []uuid.UUID, next *string, codes []string) {
		var result struct {
			Data *struct {
				Spaces struct {
					Edges []struct {
						Node struct{ ID uuid.UUID }
					}
					PageInfo struct {
						HasNextPage bool
						EndCursor   *string
					}
				}
			}
			Errors []struct {
				Extensions struct{ Code string }
			}
		}
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"first": first, "after": after}})
		require.NoError(t, err)
		before := f.trace.reads.Load()
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		for _, e := range result.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		if result.Data != nil {
			for _, edge := range result.Data.Spaces.Edges {
				ids = append(ids, edge.Node.ID)
			}
			if result.Data.Spaces.PageInfo.HasNextPage {
				next = result.Data.Spaces.PageInfo.EndCursor
			}
		}
		require.Equal(t, int64(1), f.trace.reads.Load()-before, "one page statement")
		return ids, next, codes
	}
	expected := func() (ids []uuid.UUID) {
		rows, err := f.pool.Query(ctx, `SELECT e.id FROM credential c JOIN entity e ON e.id=c.resource_id AND e.entity_type='space'
 WHERE c.actor_id=$1 AND c.role::text='member' AND (c.expires_at IS NULL OR c.expires_at>now()) ORDER BY e.created_at,e.id`, f.member)
		require.NoError(t, err)
		ids, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		return ids
	}
	member := f.actors["member"]
	whole, next, codes := list(member, 500, nil)
	require.Empty(t, codes)
	require.Nil(t, next)
	want := expected()
	require.Contains(t, want, f.eco1)
	require.Contains(t, want, f.imported)
	require.Contains(t, want, f.pinnedFirst, "a subspace the member holds the entry role on is listed at its depth")
	require.Equal(t, want, whole)
	var paged []uuid.UUID
	for page := 0; page == 0 || next != nil; page++ {
		ids, after, codes := list(member, 1, next)
		require.Empty(t, codes)
		paged, next = append(paged, ids...), after
	}
	require.Equal(t, whole, paged, "paging by one equals the whole list")
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, statement := range []string{`SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true)`,
		`UPDATE credential SET expires_at=now()-interval '1 minute' WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`} {
		args := []any{f.member}
		if strings.Contains(statement, "$2") {
			args = append(args, f.eco1)
		}
		_, err = tx.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	require.NoError(t, tx.Commit(ctx))
	expired, _, _ := list(member, 500, nil)
	require.NotContains(t, expired, f.eco1, "an expired entry role lists nothing")
	require.Equal(t, expected(), expired)
	visitor, _, codes := list(f.actors["visitor"], 500, nil)
	require.Empty(t, codes)
	require.Empty(t, visitor, "a visitor holds no entry role")
}

// The home dashboard's most active spaces: levels 0 and 1 in the asked statuses, ranked by their own
// visible events over the window less the platform policy's excluded types, each card at its tier (a private top-level
// space at its face); events of another type, hidden events, older events and a level-2 space count for nothing.
func TestSpacesMostActiveOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	var deep uuid.UUID
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `UPDATE space SET settings=settings||'{"allow_subspaces":true}' WHERE id=$1`, f.pinnedFirst)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,'deep-'||gen_random_uuid(),'Deep','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',NULL,$2)`, f.pinnedFirst, f.member).Scan(&deep))
	event := func(scope uuid.UUID, n int, kind string, visible bool, age string) {
		_, err := tx.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT $2,$3,$1,$1,$1,$4,now()-$5::interval FROM generate_series(1,$6)`, scope, kind, f.member, visible, age, n)
		require.NoError(t, err)
	}
	event(f.imported, 5, "callout-published", true, "1 day")
	event(f.pinnedFirst, 4, "callout-published", true, "2 days")
	event(f.eco1, 3, "callout-published", true, "3 days")
	event(f.privateTop, 2, "callout-published", true, "1 hour")
	event(f.eco1, 10, "whiteboard-content-modified", true, "1 day") // the policy's excluded type
	event(f.unpinnedAlpha, 9, "callout-published", false, "1 day")  // hidden
	event(f.tieFirst, 8, "callout-published", true, "20 days")      // outside a 7-day window
	event(deep, 7, "callout-published", true, "1 day")              // level 2
	require.NoError(t, tx.Commit(ctx))
	const document = `query($days:Int!,$first:Int!){spaces(filter:{mostActiveDays:$days,depths:[0,1],status:[ACTIVE]},first:$first){edges{node{id url depth isContentPublic about{displayName tagline}}}}}`
	ranked := func(actor string, days int) (ids []uuid.UUID) {
		var result struct {
			Data *struct {
				Spaces struct {
					Edges []struct {
						Node struct{ ID uuid.UUID }
					}
				}
			}
			Errors []struct {
				Extensions struct{ Code string }
			}
		}
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"days": days, "first": 20}})
		require.NoError(t, err)
		before := f.trace.reads.Load()
		request := httptest.NewRequestWithContext(app.WithActor(ctx, f.actors[actor]), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		require.Equal(t, int64(1), f.trace.reads.Load()-before, "one page statement")
		for _, edge := range result.Data.Spaces.Edges {
			ids = append(ids, edge.Node.ID)
		}
		return ids
	}
	require.Equal(t, []uuid.UUID{f.imported, f.pinnedFirst, f.eco1, f.privateTop}, ranked("visitor", 7),
		"ranked by own counted events; the private top-level space at its face")
	require.Equal(t, []uuid.UUID{f.tieFirst, f.imported, f.pinnedFirst, f.eco1, f.privateTop}, ranked("visitor", 30), "a longer window")
}

// The space shell's own fields under node (SpacePageShell): the activity score (own visible events over the platform
// policy's window, less its excluded types), the root's plan entitlements (READ_LICENSE) and the video call room
// (the platform's call base, the handle and the managed room id, else the space id, as the legacy client composed it), each
// only at its tier: null for a visitor who sees the space only at its face.
func TestSpaceShellFieldsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	event := func(scope uuid.UUID, n int, kind string, visible bool, age string) {
		_, err := tx.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 SELECT $2,$3,$1,$1,$1,$4,now()-$5::interval FROM generate_series(1,$6)`, scope, kind, f.member, visible, age, n)
		require.NoError(t, err)
	}
	event(f.imported, 3, "callout-published", true, "1 day")
	event(f.imported, 2, "whiteboard-content-modified", true, "1 day")
	event(f.imported, 1, "callout-published", false, "1 day")
	event(f.imported, 4, "callout-published", true, "10 days") // outside the policy's 7-day window
	require.NoError(t, tx.Commit(ctx))
	const document = `query($id:UUID!){node(id:$id){id ... on Space{handle activityScore videoCallUrl entitlements{name}}}}`
	read := func(actor string, id uuid.UUID) map[string]any {
		var result struct {
			Data struct {
				Node map[string]any
			}
			Errors []struct{ Message string }
		}
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"id": id}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, f.actors[actor]), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result.Data.Node
	}
	var handle string
	var entitlements []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.handle,ARRAY(SELECT x.entitlement FROM space_entitlements($1) x ORDER BY 1)
 FROM entity e WHERE e.id=$1`, f.imported).Scan(&handle, &entitlements))
	member := read("member", f.imported)
	require.EqualValues(t, 3, member["activityScore"])
	require.Equal(t, "https://meet.jit.si/"+handle+"-"+f.imported.String(), member["videoCallUrl"], "no managed room: the space's id")
	listed := member["entitlements"].([]any)
	served := make([]string, 0, len(listed))
	for _, entitlement := range listed {
		served = append(served, entitlement.(map[string]any)["name"].(string))
	}
	require.ElementsMatch(t, entitlements, served, "the root's active plan entitlements")
	room := uuid.Must(uuid.NewV7())
	_, err = f.pool.Exec(ctx, `UPDATE space SET settings=settings||jsonb_build_object('video_call_room_id',$2::text) WHERE id=$1`, f.imported, room)
	require.NoError(t, err)
	require.Equal(t, "https://meet.jit.si/"+handle+"-"+room.String(), read("member", f.imported)["videoCallUrl"], "the managed room")
	visitorFace := read("visitor", f.privateTop)
	require.Nil(t, visitorFace["activityScore"], "null without READ")
	require.Nil(t, visitorFace["videoCallUrl"])
	require.Nil(t, visitorFace["entitlements"])
}

// Space.lastActivityAt: the newest event in the space's own scope that the feed would show the reader (visible, less the
// policy's excluded types, on content the reader may READ), at any age back to the month the space was created in; null
// without one and for a visitor who sees the space only at its face. A subspace's event is its own, not its parent's.
// Selecting the field adds one statement for the whole page, and one more round, each taking twice the candidates of the
// one before, only while a space's candidates are all on content the reader may not open.
func TestSpaceLastActivityAtOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	// the walk stops at the month a space was created in; these spaces' events reach back years, as imported ones do
	_, err := f.pool.Exec(ctx, `UPDATE entity SET created_at=now()-interval '5 years',updated_at=now() WHERE id=ANY($1)`,
		[]uuid.UUID{f.eco1, f.imported, f.pinnedFirst, f.pinnedSecond, f.unpinnedLowOrder, f.unpinnedAlpha, f.tieFirst, f.tieSecond,
			f.privateTop, f.hiddenParent})
	require.NoError(t, err)
	on := func(scope, subject uuid.UUID, kind string, visible bool, age string) time.Time {
		var at time.Time
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
 VALUES($3,$4,$2,$1,$1,$5,date_trunc('milliseconds',now()-$6::interval)) RETURNING created_at`, scope, subject, kind, f.member, visible, age).Scan(&at))
		return at.UTC()
	}
	event := func(scope uuid.UUID, kind string, visible bool, age string) time.Time {
		return on(scope, scope, kind, visible, age)
	}
	parentLast := event(f.imported, "callout-published", true, "3 days")
	event(f.imported, "callout-published", true, "40 days")
	event(f.imported, "whiteboard-content-modified", true, "1 hour") // excluded by the platform policy
	event(f.imported, "callout-published", false, "2 hours")         // not visible
	subspaceLast := event(f.pinnedFirst, "callout-published", true, "1 minute")
	ecoLast := event(f.eco1, "callout-published", true, "400 days") // found only by a deep window

	// the viewer roots (recent spaces, the account's hosted spaces) merge their space selections into the page's
	store := registeredStore(t, pgscope.New(f.pool))
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store},
			Viewer: &app.ViewerService{Reader: store, Accounts: store, Subtree: reader}}}}), true, false)
	read := func(actor, document string, id uuid.UUID) (map[string]any, int64) {
		var result struct {
			Data   map[string]any
			Errors []struct{ Message string }
		}
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"id": id}})
		require.NoError(t, err)
		before := f.trace.reads.Load()
		request := httptest.NewRequestWithContext(app.WithActor(ctx, f.actors[actor]), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result.Data, f.trace.reads.Load() - before
	}
	at := func(value any) *time.Time {
		if value == nil {
			return nil
		}
		parsed, err := time.Parse(time.RFC3339Nano, value.(string))
		require.NoError(t, err)
		parsed = parsed.UTC()
		return &parsed
	}
	const node = `query($id:UUID!){node(id:$id){id ... on Space{lastActivityAt activityScore}}}`
	parent, parentStatements := read("member", node, f.imported)
	require.Equal(t, parentLast, *at(parent["node"].(map[string]any)["lastActivityAt"]), "the newest visible, counted event of the space itself")
	require.EqualValues(t, 1, parent["node"].(map[string]any)["activityScore"], "the score keeps its window and exclusions")

	// one page of the parent's children, each answered by the same set read
	const children = `query($id:UUID!){spaces(filter:{parent:$id,kind:SPACE},first:20){edges{node{id lastActivityAt}}}}`
	page, statements := read("member", children, f.imported)
	listed := map[uuid.UUID]*time.Time{}
	for _, edge := range page["spaces"].(map[string]any)["edges"].([]any) {
		face := edge.(map[string]any)["node"].(map[string]any)
		listed[uuid.MustParse(face["id"].(string))] = at(face["lastActivityAt"])
	}
	require.Len(t, listed, 6)
	require.Equal(t, subspaceLast, *listed[f.pinnedFirst], "a subspace's event is its own")
	require.Contains(t, listed, f.unpinnedAlpha)
	require.Nil(t, listed[f.unpinnedAlpha], "null without any event")
	_, without := read("member", `query($id:UUID!){spaces(filter:{parent:$id,kind:SPACE},first:20){edges{node{id}}}}`, f.imported)
	require.Equal(t, without+1, statements, "the field adds one statement for the page")

	eco, _ := read("member", node, f.eco1)
	require.Equal(t, ecoLast, *at(eco["node"].(map[string]any)["lastActivityAt"]), "an event older than a year")

	// spaces listed through a relation come through the actor-face collector, which casts the selected field names to the
	// read-field enum: before the field had its own label this read failed INTERNAL ("invalid input value for enum
	// authz_read_field: lastActivityAt"), and read() refuses any error
	memberOf, _ := read("member", `query($id:UUID!){node(id:$id){... on User{memberships{space{id lastActivityAt}}}}}`, f.member)
	related := map[uuid.UUID]*time.Time{}
	for _, membership := range memberOf["node"].(map[string]any)["memberships"].([]any) {
		face := membership.(map[string]any)["space"].(map[string]any)
		related[uuid.MustParse(face["id"].(string))] = at(face["lastActivityAt"])
	}
	require.NotNil(t, related[f.imported], "a space listed through a relation")
	require.Equal(t, parentLast, *related[f.imported])
	require.NotNil(t, related[f.eco1])
	require.Equal(t, ecoLast, *related[f.eco1])

	// every other way a space face is listed carries the field the same way
	answers := func(caller, document string, id uuid.UUID, path ...string) map[uuid.UUID]*time.Time {
		data, _ := read(caller, document, id)
		var walk func(value any, path []string)
		out := map[uuid.UUID]*time.Time{}
		walk = func(value any, path []string) {
			switch v := value.(type) {
			case []any:
				for _, item := range v {
					walk(item, path)
				}
			case map[string]any:
				if len(path) == 0 {
					out[uuid.MustParse(v["id"].(string))] = at(v["lastActivityAt"])
					return
				}
				walk(v[path[0]], path[1:])
			}
		}
		walk(data, path)
		return out
	}
	for name, c := range map[string]struct {
		document string
		path     []string
		want     map[uuid.UUID]time.Time
	}{
		"top level": {`{spaces(filter:{kind:SPACE},first:500){edges{node{id lastActivityAt}}}}`,
			[]string{"spaces", "edges", "node"}, map[uuid.UUID]time.Time{f.imported: parentLast, f.eco1: ecoLast}},
		"recent spaces (merged selection)": {`{viewer{recentSpaces(first:10){space{id lastActivityAt}}}}`,
			[]string{"viewer", "recentSpaces", "space"}, map[uuid.UUID]time.Time{f.imported: parentLast, f.eco1: ecoLast}},
		"hosted by the viewer's account (merged selection)": {`{viewer{account{hosted{spaces{id lastActivityAt}}}}}`,
			[]string{"viewer", "account", "hosted", "spaces"}, map[uuid.UUID]time.Time{f.imported: parentLast}},
	} {
		got := answers("member", c.document, f.imported, c.path...)
		for id, want := range c.want {
			require.Contains(t, got, id, name)
			require.NotNil(t, got[id], name)
			require.Equal(t, want, *got[id], name)
		}
	}

	event(f.privateTop, "callout-published", true, "1 hour") // so only the gate keeps the visitor's answer null
	visitorFace, _ := read("visitor", node, f.privateTop)
	require.Nil(t, visitorFace["node"].(map[string]any)["lastActivityAt"], "null without READ")

	// newer events on content the member may not open, more than one round's candidates, in front of the readable one
	for minutes := range 9 {
		on(f.imported, f.privateTop, "callout-published", true, fmt.Sprintf("%d minutes", minutes+1))
	}
	screened, rounds := read("member", node, f.imported)
	require.Equal(t, parentLast, *at(screened["node"].(map[string]any)["lastActivityAt"]), "the feed's newest event the member may open")
	require.Equal(t, parentStatements+1, rounds, "one more round, without the unreadable subjects")

	// 72 more, three in a row on each of 24 posts the member cannot open, between those and the readable event: with the
	// nine before, E=81 unreadable events in front; the rounds take 8, 16, 32 and 64, within 1+log2(E/8+1)
	_, err = f.pool.Exec(ctx, `WITH posts AS (SELECT n,create_entity_with_profile('post',$2,NULL,'Hidden '||n,NULL,NULL,$3) AS id
	 FROM generate_series(0,23) n), typed AS (INSERT INTO post(id,content_kind) SELECT id,'text' FROM posts)
	 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
	 SELECT 'post-created',$3,p.id,$1,$1,date_trunc('milliseconds',now()-(10+3*p.n+j)*interval '1 minute') FROM posts p CROSS JOIN generate_series(0,2) j`,
		f.imported, f.privateTop, f.owner)
	require.NoError(t, err)
	crowded, crowdedRounds := read("member", node, f.imported)
	require.Equal(t, parentLast, *at(crowded["node"].(map[string]any)["lastActivityAt"]), "past 24 subjects the member may not open")
	require.Equal(t, parentStatements+3, crowdedRounds, "four rounds for 81 unreadable events over 25 subjects")

	// the same for an admin's events on a draft post the member cannot open, in front of an event 400 days old
	var draft uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,NULL,'Draft',NULL,NULL,$2),'text'
	 RETURNING id`, f.eco1, f.owner).Scan(&draft))
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
	 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, draft)
	require.NoError(t, err)
	for minutes := range 9 {
		on(f.eco1, draft, "post-created", true, fmt.Sprintf("%d minutes", minutes+1))
	}
	unopened, _ := read("member", `query($id:UUID!){node(id:$id){id}}`, draft)
	require.Nil(t, unopened["node"], "the member cannot open the draft")
	drafted, _ := read("member", node, f.eco1)
	require.Equal(t, ecoLast, *at(drafted["node"].(map[string]any)["lastActivityAt"]), "a draft the member cannot open is skipped")
}

// The client's V2DashboardRecentSpaces with the fragments it spreads, verbatim (client-web
// src/main/crdPages/dashboard/v2/V2Dashboard.v2.graphql, src/domain/common/visual/v2/V2FileRef.v2.graphql).
const dashboardRecentSpacesDocument = `query V2DashboardRecentSpaces($first: Int!) {
  viewer {
    id
    recentSpaces(first: $first) {
      lastParticipatedAt
      space {
        ...V2DashboardSpaceCard
      }
    }
    homeSpace {
      ...V2DashboardSpaceCard
    }
  }
}

fragment V2DashboardSpaceCard on Space {
  id
  url
  depth
  isContentPublic
  about {
    displayName
    tagline
    facets(namespace: "profile", names: ["avatar", "card"]) { namespace name value }
  }
}

`

// Viewer.recentSpaces as /home's V2DashboardRecentSpaces reads it with the home space card:
// the spaces at any depth the viewer holds the entry role on directly, by its own latest activity there (several events
// in one space: one row, its latest), latest first and cut at first; activity in a space it holds no live entry role on
// (none, or expired), another actor's activity, and a joined space without activity list nothing; each row carries its
// latest participation and the space card; the home space answers the same card. Legacy me.service.ts:366-405,
// activity.service.ts:320-380.
func TestViewerRecentSpacesOverHTTP(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true)`, []any{f.member}},
		// the member's home space, as the settings write stores it; the lead's settings without one (a user is created with
		// its settings, create_graph.go:231, which this fixture's database helper does not write)
		{`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by) SELECT u.id,t.id,u.value,$1::uuid
 FROM attribute_type t,(VALUES($1::uuid,jsonb_build_object('home_space',jsonb_build_object('id',$2::uuid))),($3::uuid,'{}'::jsonb)) u(id,value)
 WHERE t.namespace='core' AND t.name='user_settings'
 ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=entity_attribute.value||EXCLUDED.value,updated_by=EXCLUDED.updated_by`, []any{f.member, f.imported, f.lead}},
		// the member creates the dialog's subspaces and holds their entry role (a joined space it never acted in: tieFirst);
		// its entry role on unpinnedAlpha expires
		{`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'member'),($1,$4,'member') ON CONFLICT DO NOTHING`,
			[]any{f.member, f.pinnedFirst, f.tieFirst, f.unpinnedAlpha}},
		{`UPDATE credential SET expires_at=now()-interval '1 day' WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`,
			[]any{f.member, f.unpinnedAlpha}},
	} {
		_, err = tx.Exec(ctx, step.sql, step.args...)
		require.NoError(t, err, step.sql)
	}
	event := func(actor, scope, root uuid.UUID, age string) {
		_, err := tx.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at) VALUES('callout-published',$1,$2,$2,$3,now()-$4::interval)`,
			actor, scope, root, age)
		require.NoError(t, err)
	}
	event(f.member, f.pinnedFirst, f.imported, "30 minutes") // a subspace it joined directly: the latest
	event(f.member, f.imported, f.imported, "1 hour")
	event(f.member, f.imported, f.imported, "3 days") // the same space again: one row, its latest
	event(f.member, f.eco1, f.eco1, "2 hours")
	event(f.member, f.privateTop, f.privateTop, "1 minute")   // no entry role there
	event(f.member, f.unpinnedAlpha, f.imported, "2 minutes") // its entry role there expired
	event(f.lead, f.eco1, f.eco1, "5 minutes")                // another actor's participation
	require.NoError(t, tx.Commit(ctx))
	last := func(scope uuid.UUID) (at time.Time) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT max(created_at) FROM activity WHERE actor_id=$1 AND scope_id=$2`, f.member, scope).Scan(&at))
		return at
	}
	store := registeredStore(t, pgscope.New(f.pool))
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader,
			Viewer: &app.ViewerService{Reader: store, Accounts: store, Subtree: reader}}}}), true, false)
	type card struct {
		ID              uuid.UUID
		URL             string
		Depth           int
		IsContentPublic bool
		About           struct{ DisplayName, Tagline string }
	}
	type participation struct {
		LastParticipatedAt time.Time
		Space              card
	}
	type answer struct {
		Data *struct {
			Viewer struct {
				ID                        uuid.UUID
				RecentSpaces, Short, Long []participation
				HomeSpace                 *card
			}
		}
		Errors []struct {
			Message    string
			Extensions struct{ Code string }
		}
		Extensions struct {
			SQL      int `json:"sqlQueries"`
			Controls int `json:"sqlControls"`
		}
	}
	askDocument := func(actor app.ActorContext, document string, first int) (result answer) {
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"first": first}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result
	}
	ask := func(actor app.ActorContext, first int) answer {
		return askDocument(actor, dashboardRecentSpacesDocument, first)
	}
	answered := ask(f.actors["member"], 5)
	require.Equal(t, 2, answered.Extensions.SQL, "one actor bind and one page for recent and home")
	require.Equal(t, 2, answered.Extensions.Controls)
	member := answered.Data.Viewer
	recent := make([]uuid.UUID, 0, len(member.RecentSpaces))
	for _, row := range member.RecentSpaces {
		recent = append(recent, row.Space.ID)
		require.True(t, row.LastParticipatedAt.Equal(last(row.Space.ID)), "its own latest participation in %s", row.Space.ID)
	}
	require.Equal(t, []uuid.UUID{f.pinnedFirst, f.imported, f.eco1}, recent, "directly joined, latest own activity first")
	var subspace string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, f.pinnedFirst).Scan(&subspace))
	require.Equal(t, card{ID: f.pinnedFirst, URL: "/imported-" + f.imported.String() + "/challenges/" + subspace, Depth: 1, IsContentPublic: true,
		About: struct{ DisplayName, Tagline string }{"Delta", ""}}, member.RecentSpaces[0].Space, "a subspace's card at its depth under its parent's URL")
	require.Equal(t, "Imported space", member.RecentSpaces[1].Space.About.DisplayName)
	require.NotNil(t, member.HomeSpace, "the home space answers the same card")
	require.Equal(t, card{ID: f.imported, URL: "/imported-" + f.imported.String(), Depth: 0, IsContentPublic: true,
		About: struct{ DisplayName, Tagline string }{"Imported space", "Imported tagline"}}, *member.HomeSpace)
	cut := ask(f.actors["member"], 2).Data.Viewer.RecentSpaces
	require.Len(t, cut, 2)
	require.Equal(t, []uuid.UUID{f.pinnedFirst, f.imported}, []uuid.UUID{cut[0].Space.ID, cut[1].Space.ID}, "cut at first after ordering")
	lead := ask(f.actors["lead"], 5).Data.Viewer.RecentSpaces
	require.Empty(t, lead, "the lead's eco1 activity is in a space it holds no entry role on")
	visitor := ask(f.actors["visitor"], 5)
	require.Empty(t, visitor.Data.Viewer.RecentSpaces)
	require.Zero(t, visitor.Extensions.SQL, "an anonymous viewer reads nothing")
	const aliases = `query($first: Int!) { viewer {
	  short: recentSpaces(first: 1) { space { id url } }
	  long: recentSpaces(first: $first) {
	    lastParticipatedAt
	    space { id about { displayName } }
	  }
	  homeSpace { id }
	} }`
	aliased := askDocument(f.actors["member"], aliases, 5)
	require.Equal(t, 2, aliased.Extensions.SQL)
	require.Equal(t, 2, aliased.Extensions.Controls)
	short, long := aliased.Data.Viewer.Short, aliased.Data.Viewer.Long
	require.Len(t, short, 1)
	require.Equal(t, f.pinnedFirst, short[0].Space.ID)
	require.Equal(t, member.RecentSpaces[0].Space.URL, short[0].Space.URL)
	require.Empty(t, short[0].Space.About.DisplayName, "each alias returns only its selected leaves")
	require.Len(t, long, 3)
	require.Equal(t, "Delta", long[0].Space.About.DisplayName)
	require.Equal(t, f.imported, long[1].Space.ID)
	require.Equal(t, f.eco1, long[2].Space.ID)
	require.Equal(t, f.imported, aliased.Data.Viewer.HomeSpace.ID)
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		start := time.Now()
		result := ask(f.actors["member"], 5)
		samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQL, Elapsed: time.Since(start)})
	}
	testkit.AssertBudget(t, dashboardRecentSpacesDocument, "a member with recent spaces and a home space, the client's V2DashboardRecentSpaces", samples)
}

// The client's V2DashboardMemberships with the fragments it spreads, verbatim (client-web
// src/main/crdPages/dashboard/v2/V2Dashboard.v2.graphql, src/domain/common/visual/v2/V2FileRef.v2.graphql).
const dashboardMembershipsDocument = `query V2DashboardMemberships {
  viewer {
    id
    actor {
      id
      ... on User {
        memberships {
          roles
          space {
            ...V2DashboardSpaceCard
            activityScore
            parent {
              id
            }
          }
        }
      }
    }
  }
}

fragment V2DashboardSpaceCard on Space {
  id
  url
  depth
  isContentPublic
  about {
    displayName
    tagline
    facets(namespace: "profile", names: ["avatar", "card"]) { namespace name value }
  }
}

`

// User.memberships as /home's V2DashboardMemberships reads it on the viewer's own actor: under
// its field verdict at the platform (platform READ_USERS), the spaces the viewer holds the declared entry role on at
// any depth, each with its own live roles there and the space card, its activity score and its parent; an expired entry
// role, a lead role alone and another actor's spaces list nothing; anonymous reads nothing.
func TestViewerMembershipsOverHTTP(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newSpaceDialogFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true)`, []any{f.member}},
		{`UPDATE credential SET expires_at=now()-interval '1 day' WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`,
			[]any{f.member, f.unpinnedAlpha}},
		{`INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at) VALUES('callout-published',$1,$2,$2,$2,now()-interval '1 hour')`,
			[]any{f.member, f.imported}},
	} {
		_, err = tx.Exec(ctx, step.sql, step.args...)
		require.NoError(t, err, step.sql)
	}
	require.NoError(t, tx.Commit(ctx))
	store := registeredStore(t, pgscope.New(f.pool))
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: &app.SubtreeService{Repository: store, Accounts: store},
			Viewer: &app.ViewerService{Reader: store, Accounts: store}}}}), true, false)
	type membership struct {
		Roles []string
		Space struct {
			ID              uuid.UUID
			URL             string
			Depth           int
			IsContentPublic bool
			About           struct {
				DisplayName string
				Tagline     *string
				Facets      metaResponseFacets
			}
			ActivityScore int
			Parent        *struct{ ID uuid.UUID }
		}
	}
	type answer struct {
		Data *struct {
			Viewer struct {
				Actor *struct {
					ID          uuid.UUID
					Memberships []membership
				}
			}
		}
		Errors     []struct{ Message string }
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	ask := func(actor app.ActorContext) (result answer) {
		body, err := json.Marshal(map[string]any{"query": dashboardMembershipsDocument, "operationName": "V2DashboardMemberships"})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result
	}
	answered := ask(f.actors["member"])
	require.Equal(t, 3, answered.Extensions.SQL, "the viewer's read scope: SET, the platform field rows, and one page of the face and their cards")
	listed := map[uuid.UUID]membership{}
	for _, row := range answered.Data.Viewer.Actor.Memberships {
		listed[row.Space.ID] = row
	}
	created := []uuid.UUID{f.pinnedFirst, f.pinnedSecond, f.unpinnedLowOrder, f.tieFirst, f.tieSecond}
	require.ElementsMatch(t, append([]uuid.UUID{f.eco1, f.imported}, created...), slices.Collect(maps.Keys(listed)),
		"its entry-role spaces at any depth; the expired one, the private top and its subspaces are not listed")
	require.Equal(t, []string{"member"}, listed[f.imported].Roles)
	imported := listed[f.imported].Space
	require.Equal(t, "/imported-"+f.imported.String(), imported.URL)
	require.Equal(t, 0, imported.Depth)
	require.Nil(t, imported.Parent)
	require.Equal(t, 1, imported.ActivityScore, "its own visible activity in the window")
	require.Equal(t, "Imported space", imported.About.DisplayName)
	require.Equal(t, "Imported tagline", *imported.About.Tagline)
	require.Nil(t, imported.About.Facets.image("avatar"), "the fixture's spaces carry no images")
	require.Nil(t, imported.About.Facets.image("card"))
	for _, id := range created {
		require.Equal(t, []string{"admin", "lead", "member"}, listed[id].Roles, "the creator's live roles there")
		require.Equal(t, 1, listed[id].Space.Depth)
		require.Equal(t, f.imported, listed[id].Space.Parent.ID)
		require.True(t, listed[id].Space.IsContentPublic)
		require.Nil(t, listed[id].Space.About.Tagline)
	}
	require.Empty(t, ask(f.actors["lead"]).Data.Viewer.Actor.Memberships, "a lead role alone is not the entry role")
	visitor := ask(f.actors["visitor"])
	require.Nil(t, visitor.Data.Viewer.Actor)
	require.Zero(t, visitor.Extensions.SQL, "an anonymous viewer reads nothing")
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		start := time.Now()
		result := ask(f.actors["member"])
		samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQL, Elapsed: time.Since(start)})
	}
	testkit.AssertBudget(t, dashboardMembershipsDocument, "a member of eight spaces at depths 0 and 1, the client's V2DashboardMemberships", samples)
}
