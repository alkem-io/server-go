package graphql_test

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// spaceCommunityMembersDocument is client-web's SpaceCommunityMembers verbatim
// (src/domain/spaceAdmin/SpaceAdminCommunity/native/SpaceCommunityAdmin.v2.graphql), comments dropped.
const spaceCommunityMembersDocument = `fragment SpaceCommunityActor on Actor {
  id
  actorType
  url
  about {
    displayName
    avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
  }
  ... on User {
    firstName
    email
  }
}
query SpaceCommunityMembers($space: UUID!, $first: Int!, $after: String) {
  members(resource: $space, first: $first, after: $after) {
    edges {
      node {
        roles
        actor { ...SpaceCommunityActor }
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

type membersPageResult struct {
	Data *struct {
		Members struct {
			Edges []struct {
				Node struct{ Actor struct{ ID uuid.UUID } }
			}
			PageInfo struct {
				HasNextPage bool
				EndCursor   *string
			}
			TotalCount *int
		}
	}
	Errors     []struct{ Extensions struct{ Code string } }
	Extensions struct {
		SQL int `json:"sqlQueries"`
	}
}

// members: 500 per request through its own limit, totalCount from the members
// statement beside its admission row on every page, empty continuations included, and 501 or 0 refused.
func TestMembersPage500OverHTTP(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newCreateSpaceFixture(t)
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	ctx := t.Context()
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	creation := app.Creation{Repo: store}
	bound := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	handle := "members-" + uuid.NewString()[:8]
	space, err := creation.CreateSpace(bound, entity.PlatformID, core, app.NewSpace{Handle: &handle, Account: &f.account, Profile: app.CreationProfile{Name: "Five hundred"}})
	require.NoError(t, err)
	require.NoError(t, creation.AssignRole(bound, core, f.eco1Admin, space, credential.Role("admin")))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT (create_user_graph(NULL,'bulk-'||g||'-'||gen_random_uuid()||'@test.invalid','Bulk','Member','Bulk Member '||g)->>'user_id')::uuid,$1,'member'
 FROM generate_series(1,500) g`, space)
	require.NoError(t, err)
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Membership: &app.MembershipService{Repository: store, Repo: store, Reader: store}}}}), true, false)
	ask := func(t *testing.T, actor uuid.UUID, document string, variables map[string]any) membersPageResult {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}),
			http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result membersPageResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	const page = `query($space:UUID!,$first:Int,$after:String,$terms:String){members(resource:$space,first:$first,after:$after,terms:$terms){
 edges{node{actor{id}}} pageInfo{hasNextPage endCursor} totalCount}}`
	first := ask(t, f.eco1Admin, page, map[string]any{"space": space, "first": 500})
	require.Empty(t, first.Errors)
	require.Len(t, first.Data.Members.Edges, 500)
	require.True(t, first.Data.Members.PageInfo.HasNextPage)
	total := *first.Data.Members.TotalCount
	require.Equal(t, 501, total, "the 500 members and the space's admin")
	second := ask(t, f.eco1Admin, page, map[string]any{"space": space, "first": 500, "after": first.Data.Members.PageInfo.EndCursor})
	require.Len(t, second.Data.Members.Edges, 1)
	require.False(t, second.Data.Members.PageInfo.HasNextPage)
	seen := map[uuid.UUID]bool{second.Data.Members.Edges[0].Node.Actor.ID: true}
	for _, edge := range first.Data.Members.Edges {
		require.False(t, seen[edge.Node.Actor.ID], "each member once across the walk")
		seen[edge.Node.Actor.ID] = true
	}
	past := ask(t, f.eco1Admin, page, map[string]any{"space": space, "first": 500, "after": second.Data.Members.PageInfo.EndCursor})
	require.Empty(t, past.Errors)
	require.Empty(t, past.Data.Members.Edges)
	require.Equal(t, total, *past.Data.Members.TotalCount, "an empty continuation keeps the list's total")
	none := ask(t, f.eco1Admin, page, map[string]any{"space": space, "first": 500, "terms": "no-member-has-this-name"})
	require.Empty(t, none.Data.Members.Edges)
	require.Equal(t, 0, *none.Data.Members.TotalCount)
	require.Equal(t, "VALIDATION", ask(t, f.eco1Admin, page, map[string]any{"space": space, "first": 0}).Errors[0].Extensions.Code)
	for _, size := range []int{501, 1000, math.MaxInt32} {
		above := ask(t, f.eco1Admin, page, map[string]any{"space": space, "first": size})
		require.Empty(t, above.Errors, "a page size above the maximum is never refused")
		require.Len(t, above.Data.Members.Edges, 500, "it is served as a full page of 500")
		require.True(t, above.Data.Members.PageInfo.HasNextPage)
		require.Equal(t, first.Data.Members.PageInfo.EndCursor, above.Data.Members.PageInfo.EndCursor)
	}
	defaulted := ask(t, f.eco1Admin, page, map[string]any{"space": space})
	require.Len(t, defaulted.Data.Members.Edges, 500, "first omitted takes the default 500")
	require.NotEmpty(t, ask(t, f.outsider, page, map[string]any{"space": space, "first": 500}).Errors, "an outsider is refused the private roster")
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		result := ask(t, f.eco1Admin, spaceCommunityMembersDocument, map[string]any{"space": space, "first": 500})
		require.Empty(t, result.Errors)
		require.Len(t, result.Data.Members.Edges, 500)
		samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQL, Elapsed: time.Since(start)})
	}
	require.Equal(t, 3, samples[0].SQLQueries, "the bound session, the members statement and one face page")
	testkit.AssertBudget(t, spaceCommunityMembersDocument, "a 501-member space at first 500, the client's SpaceCommunityMembers", samples)
}

// The complete authorized lists behind the community export: a 1,200-member
// roster and 600 requests walked to the end at their limits, each row once; User.email only under READ_USER_PII.
func TestRosterAndRequestsWalkComplete(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
 SELECT (create_user_graph(NULL,'walk-'||g||'-'||gen_random_uuid()||'@test.invalid','Walk','Member','Walk Member '||g)->>'user_id')::uuid,$1,'member'
 FROM generate_series(1,501) g`, f.space)
	require.NoError(t, err)
	invitees := make([]uuid.UUID, 0, 501)
	rows, err := f.pool.Query(t.Context(), `SELECT (create_user_graph(NULL,'invitee-'||g||'-'||gen_random_uuid()||'@test.invalid',
 'Walk','Invitee','Walk Invitee '||g)->>'user_id')::uuid FROM generate_series(1,501) g`)
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		invitees = append(invitees, id)
	}
	require.NoError(t, rows.Err())
	f.invite(t, f.admin, map[string]any{"actors": invitees})
	type page struct {
		Edges []struct {
			Node json.RawMessage
		}
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
	}
	walk := func(t *testing.T, viewer uuid.UUID, document, root string) (rows []json.RawMessage, pages int) {
		t.Helper()
		var after *string
		for {
			answer := f.do(t, viewer, document, map[string]any{"resource": f.space, "first": 500, "after": after})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			var data map[string]page
			require.NoError(t, json.Unmarshal(answer.Data, &data))
			for _, edge := range data[root].Edges {
				rows = append(rows, edge.Node)
			}
			if pages++; !data[root].PageInfo.HasNextPage {
				return rows, pages
			}
			after = data[root].PageInfo.EndCursor
		}
	}
	const members = `query($resource:UUID!,$first:Int,$after:String){members(resource:$resource,first:$first,after:$after){
 edges{node{actor{id ... on User{email}}}} pageInfo{hasNextPage endCursor}}}`
	emailsShown := func(t *testing.T, viewer uuid.UUID) (ids map[uuid.UUID]bool, shown int) {
		t.Helper()
		rows, pages := walk(t, viewer, members, "members")
		require.Equal(t, 3, pages)
		ids = map[uuid.UUID]bool{}
		for _, raw := range rows {
			var node struct {
				Actor struct {
					ID    uuid.UUID
					Email *string
				}
			}
			require.NoError(t, json.Unmarshal(raw, &node))
			require.False(t, ids[node.Actor.ID], "each member once")
			ids[node.Actor.ID] = true
			if node.Actor.Email != nil {
				shown++
			}
		}
		return ids, shown
	}
	roster, shown := emailsShown(t, f.admin)
	// members lists every role holder: the 501 members, the space's admin and the 501 invitees (their invitee role).
	// One more than a page of each is the least that crosses a page boundary inside both groups.
	require.Len(t, roster, 1003)
	require.Equal(t, 502, shown, "the seeded READ_USER_PII gives the space admin its members' emails, not the invitees'")
	f.grant(t, f.admin, entity.PlatformID, "users-admin")
	_, shown = emailsShown(t, f.admin)
	require.Equal(t, 1003, shown, "READ_USER_PII through the users admin role shows every email")

	requests, pages := walk(t, f.admin, `query($resource:UUID,$first:Int,$after:String){requests(resource:$resource,first:$first,after:$after){
 edges{node{id email}} pageInfo{hasNextPage endCursor}}}`, "requests")
	require.Equal(t, 2, pages)
	seen := map[uuid.UUID]bool{}
	for _, raw := range requests {
		var node struct{ ID uuid.UUID }
		require.NoError(t, json.Unmarshal(raw, &node))
		require.False(t, seen[node.ID], "each request once")
		seen[node.ID] = true
	}
	require.Len(t, seen, 501)
}
