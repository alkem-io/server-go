package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
	"github.com/vektah/gqlparser/v2/parser"

	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestAdminUsersConsoleOverHTTP covers the C8 Users and Licensing Users workloads on the mounted actor listing.
func TestAdminUsersConsoleOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	f := documentFixtureWithSQLStats(t, true)
	ctx := t.Context()
	user := func(name string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Admin','Reads',$2)->>'user_id')::uuid`,
			uuid.NewString()+"@example.test", name).Scan(&id))
		return id
	}
	operator := user("Users console operator")
	manager := user("Licensing console operator")
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES
	($1,platform_id(),'users-admin'),($2,platform_id(),'license-manager')`, operator, manager)
	require.NoError(t, err)
	consoleUsers := make([]uuid.UUID, 0, 12)
	for i := range 12 {
		id := user(fmt.Sprintf("Console oldest %02d", 11-i))
		_, err := f.pool.Exec(ctx, `UPDATE entity SET created_at='2024-01-01'::timestamptz+make_interval(secs=>$2)
 WHERE id=$1`, id, i)
		require.NoError(t, err)
		consoleUsers = append(consoleUsers, id)
	}
	const query = `query($after:String,$filter:ActorFilter!){actors(filter:$filter,first:10,after:$after){
 totalCount pageInfo{endCursor hasNextPage} edges{node{id ... on User{url email account{id}}}}
}}`
	type resultPage struct {
		Actors struct {
			TotalCount int
			PageInfo   struct {
				EndCursor   *string
				HasNextPage bool
			}
			Edges []struct {
				Node struct {
					ID      uuid.UUID
					URL     string
					Email   *string
					Account *struct{ ID uuid.UUID }
				}
			}
		}
	}
	var result resultPage
	filter := map[string]any{"admin": true, "types": []string{"user"}, "terms": "Console oldest"}
	for _, caller := range []uuid.UUID{operator, manager} {
		variables := map[string]any{"filter": filter}
		for _, window := range [][]uuid.UUID{consoleUsers[:10], consoleUsers[10:]} {
			require.Empty(t, f.call(t, caller, query, variables, &result))
			require.Equal(t, 12, result.Actors.TotalCount)
			require.Len(t, result.Actors.Edges, len(window))
			for i, edge := range result.Actors.Edges {
				require.Equal(t, window[i], edge.Node.ID)
				require.True(t, strings.HasPrefix(edge.Node.URL, "/user/"))
				require.NotNil(t, edge.Node.Account)
				require.NotEqual(t, uuid.Nil, edge.Node.Account.ID)
				if caller == operator {
					require.NotNil(t, edge.Node.Email)
				} else {
					require.Nil(t, edge.Node.Email)
				}
			}
			require.Equal(t, len(window) == 10, result.Actors.PageInfo.HasNextPage)
			variables["after"] = result.Actors.PageInfo.EndCursor
		}
	}
	var traced struct {
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	require.NoError(t, json.Unmarshal(f.graphql(t, ctx, manager, query, map[string]any{"filter": filter}).Body.Bytes(), &traced))
	// Showing the newly readable account IDs adds the existing batched ReadActorAccounts; the selected totalCount is a
	// statement of its own beside the page's one round (#237).
	require.Equal(t, 5, traced.Extensions.SQL)

	_, err = f.pool.Exec(ctx, `UPDATE "user" SET first_name='ListSearchProbe' WHERE id=$1`, consoleUsers[0])
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE "user" SET email='listsearchprobe@example.test' WHERE id=$1`, consoleUsers[1])
	require.NoError(t, err)
	filter = map[string]any{"admin": true, "types": []string{"user"}, "nameOrEmail": "ListSearchProbe"}
	require.Empty(t, f.call(t, operator, query, map[string]any{"filter": filter}, &result))
	require.Len(t, result.Actors.Edges, 2)
	require.Equal(t, consoleUsers[0], result.Actors.Edges[0].Node.ID)
	require.Equal(t, consoleUsers[1], result.Actors.Edges[1].Node.ID)
	// The licensing console matches names, and an address only where it reads it (none here).
	require.Empty(t, f.call(t, manager, query, map[string]any{"filter": filter}, &result))
	require.Len(t, result.Actors.Edges, 1)
	require.Equal(t, consoleUsers[0], result.Actors.Edges[0].Node.ID, "matched by its first name")
	require.Equal(t, 1, result.Actors.TotalCount)
	require.Nil(t, result.Actors.Edges[0].Node.Email)
	filter["nameOrEmail"] = "No matching address"
	require.Empty(t, f.call(t, manager, query, map[string]any{"filter": filter}, &result))
	require.Empty(t, result.Actors.Edges)
}

func TestAdminVirtualContributorsOverHTTP(t *testing.T) {
	t.Parallel()
	faults := &fileFaults{}
	f := documentFixtureWithSQLStats(t, true, faults)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	states := []struct{ stored, public string }{{"public", "PUBLIC"}, {"own_organization", "ACCOUNT"}, {"direct_link", "HIDDEN"}}
	ids := make([]uuid.UUID, 12)
	for i := range ids {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph(
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,$2,'generic','{}','none',p_created_by=>$1)->>'agent_id')::uuid`,
			f.admin, fmt.Sprintf("Console contributor %02d", 11-i)).Scan(&ids[i]))
		_, err = f.pool.Exec(ctx, `UPDATE agent SET listed=$2,discovery_scope=$3 WHERE id=$1`, ids[i], i%2 == 0, states[i%len(states)].stored)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `UPDATE entity SET created_at='2024-01-01'::timestamptz+make_interval(secs=>$2) WHERE id=$1`, ids[i], i)
		require.NoError(t, err)
	}
	const list = `query($after:String){actors(filter:{admin:true,types:["virtual_contributor"]},first:10,after:$after){
 pageInfo{endCursor hasNextPage} edges{node{id about{displayName} ... on Agent{listed searchVisibility account{id host{id}}}}}
}}`
	type agent struct {
		ID               uuid.UUID
		Listed           bool
		SearchVisibility string
		Account          *struct {
			ID   uuid.UUID
			Host *struct{ ID uuid.UUID }
		}
	}
	var data struct {
		Actors struct {
			PageInfo struct {
				EndCursor   *string
				HasNextPage bool
			}
			Edges []struct{ Node agent }
		}
	}
	vars := map[string]any{}
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, ids[0]).Scan(&account))
	for page, window := range [][]uuid.UUID{ids[:10], ids[10:]} {
		require.Empty(t, f.call(t, f.admin, list, vars, &data))
		require.Len(t, data.Actors.Edges, len(window))
		for i, edge := range data.Actors.Edges {
			row := page*10 + i
			require.Equal(t, window[i], edge.Node.ID)
			require.Equal(t, row%2 == 0, edge.Node.Listed)
			require.Equal(t, states[row%len(states)].public, edge.Node.SearchVisibility)
			require.NotNil(t, edge.Node.Account)
			require.Equal(t, account, edge.Node.Account.ID)
			require.NotNil(t, edge.Node.Account.Host)
			require.Equal(t, f.admin, edge.Node.Account.Host.ID)
		}
		require.Equal(t, page == 0, data.Actors.PageInfo.HasNextPage)
		vars["after"] = data.Actors.PageInfo.EndCursor
	}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, list, nil, &data))
	var traced struct {
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	require.NoError(t, json.Unmarshal(f.graphql(t, ctx, f.admin, list, nil).Body.Bytes(), &traced))
	require.Equal(t, 5, traced.Extensions.SQL)
	withoutListingFields := strings.Replace(list, "listed searchVisibility ", "", 1)
	require.NoError(t, json.Unmarshal(f.graphql(t, ctx, f.admin, withoutListingFields, nil).Body.Bytes(), &traced))
	require.Equal(t, 4, traced.Extensions.SQL)
	faults.fail.Store(new("ReadAgentListingFields"))
	require.NotEmpty(t, f.call(t, f.admin, list, nil, &data))
	faults.fail.Store(nil)
	const accountIDOnly = `query($id:UUID!){node(id:$id){... on Agent{account{id}}}}`
	var found struct{ Node agent }
	require.Empty(t, f.call(t, f.admin, accountIDOnly, map[string]any{"id": ids[0]}, &found))
	require.NotNil(t, found.Node.Account)
	require.Equal(t, account, found.Node.Account.ID)

	private := ids[1] // an own-organization VC, outside the outsider's account
	_, err = f.pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ_META',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='anonymous' ORDER BY c.id LIMIT 1`, private)
	require.NoError(t, err)
	var visible map[string]any
	require.Empty(t, f.call(t, f.outsider, `query($ids:[UUID!]){actors(filter:{ids:$ids,types:["virtual_contributor"]}){edges{node{id about{displayName}}}}}`,
		map[string]any{"ids": []uuid.UUID{private}}, &visible))
	require.Contains(t, fmt.Sprint(visible), private.String())
	require.Contains(t, f.call(t, f.outsider, `query($ids:[UUID!]){actors(filter:{ids:$ids,types:["virtual_contributor"]}){edges{node{... on Agent{listed}}}}}`,
		map[string]any{"ids": []uuid.UUID{private}}, &visible), "FORBIDDEN")
	require.Contains(t, f.call(t, f.outsider, `query($ids:[UUID!]){actors(filter:{ids:$ids,types:["virtual_contributor"]}){edges{node{... on Agent{searchVisibility}}}}}`,
		map[string]any{"ids": []uuid.UUID{private}}, &visible), "FORBIDDEN")
}

// TestAdminReadsMountedInCore: the admin listing and inspectAccess through core's own
// wiring, so a spaces.go that mounts neither service fails here; one case per filter key and the organization picker.
func TestAdminReadsMountedInCore(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	f := documentFixtureWithSQLStats(t, true)
	ctx := t.Context()
	user := func(name string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Admin','Reads',$2)->>'user_id')::uuid`,
			uuid.NewString()+"@example.test", name).Scan(&id))
		return id
	}
	hold := func(actor, resource uuid.UUID, role string) {
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3::text::public.authz_credential_role)`, actor, resource, role)
		require.NoError(t, err)
	}
	platform := func(actor uuid.UUID, roles ...string) {
		for _, role := range roles {
			hold(actor, uuid.MustParse("00000000-0000-0000-0000-000000000001"), role)
		}
	}
	operator, ops, plain := user("Users operator"), user("Operations admin"), user("Registered caller")
	platform(operator, "users-admin")
	platform(ops, "operations-admin")
	supporter := user("Support holder")
	platform(supporter, "support")
	licensing := user("Licence lists reader")
	platform(licensing, "license-manager")
	type actorsPage struct {
		Actors struct {
			TotalCount *int
			Edges      []struct {
				Node struct {
					ID    uuid.UUID
					Email *string
				}
			}
		}
	}
	list := func(t *testing.T, caller uuid.UUID, filter string) (actorsPage, []string) {
		t.Helper()
		var page actorsPage
		codes := f.call(t, caller, `{actors(filter:`+filter+`, first: 20){totalCount edges{node{id ... on User{email}}}}}`, nil, &page)
		return page, codes
	}
	statements := func(t *testing.T, caller uuid.UUID, document string, variables map[string]any) int {
		t.Helper()
		f.graphql(t, ctx, caller, document, variables) // warm: a cold connection loads its codecs
		var answer struct {
			Extensions struct {
				SQL int `json:"sqlQueries"`
			}
		}
		require.NoError(t, json.Unmarshal(f.graphql(t, ctx, caller, document, variables).Body.Bytes(), &answer))
		t.Logf("%d statements: %.60s", answer.Extensions.SQL, document)
		return answer.Extensions.SQL
	}
	ids := func(page actorsPage) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(page.Actors.Edges))
		for _, edge := range page.Actors.Edges {
			out = append(out, edge.Node.ID)
		}
		return out
	}

	expect := func(t *testing.T, caller uuid.UUID, filter string, want []uuid.UUID, shown ...uuid.UUID) {
		t.Helper()
		got, codes := list(t, caller, filter)
		require.Empty(t, codes, filter)
		require.ElementsMatch(t, want, ids(got), filter)
		require.Equal(t, len(want), *got.Actors.TotalCount, filter)
		addressed := make([]uuid.UUID, 0, len(shown))
		for _, edge := range got.Actors.Edges {
			if edge.Node.Email != nil {
				addressed = append(addressed, edge.Node.ID)
			}
		}
		require.ElementsMatch(t, shown, addressed, filter)
	}
	address := func(id uuid.UUID) (email string) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, id).Scan(&email))
		return email
	}
	miss := "no-such-address-" + uuid.NewString()

	t.Run("an address matches only under READ_USER_PII", func(t *testing.T) {
		all, codes := list(t, operator, `{types:["user"], email:"@example.test"}`)
		require.Empty(t, codes)
		require.NotEmpty(t, all.Actors.Edges)
		for _, edge := range all.Actors.Edges {
			require.NotNil(t, edge.Node.Email, "users-admin reads every address")
		}
		// The licence lists reader holds PLATFORM_LIST_USERS, and READ_USER_PII on itself alone.
		for _, term := range []string{"email", "nameOrEmail"} {
			expect(t, licensing, `{types:["user"], `+term+`:"`+address(operator)+`"}`, nil)
			expect(t, licensing, `{types:["user"], `+term+`:"`+address(licensing)+`"}`, []uuid.UUID{licensing}, licensing)
			expect(t, licensing, `{types:["user"], `+term+`:"`+miss+`"}`, nil)
			expect(t, operator, `{types:["user"], `+term+`:"`+address(licensing)+`"}`, []uuid.UUID{licensing}, licensing)
			_, hit := list(t, supporter, `{types:["user"], `+term+`:"@example.test"}`)
			_, none := list(t, supporter, `{types:["user"], `+term+`:"`+miss+`"}`)
			require.Equal(t, [][]string{{"FORBIDDEN"}, {"FORBIDDEN"}}, [][]string{hit, none}, "support holds no users list privilege")
		}
		expect(t, licensing, `{types:["user"], nameOrEmail:"Users operator"}`, []uuid.UUID{operator})
	})

	t.Run("a role roster matches names for its readers and addresses under READ_USER_PII", func(t *testing.T) {
		for _, reader := range []string{"roles-admin", "audit-reader"} {
			holder := user("Only " + reader + " searching")
			platform(holder, reader)
			expect(t, holder, `{types:["user"], platformRole:"support", nameOrEmail:"Support holder"}`, []uuid.UUID{supporter})
			for _, term := range []string{"email", "nameOrEmail"} {
				expect(t, holder, `{types:["user"], platformRole:"support", `+term+`:"`+address(supporter)+`"}`, nil)
				expect(t, holder, `{types:["user"], platformRole:"support", `+term+`:"`+miss+`"}`, nil)
			}
		}
		both := user("Roles and users admin")
		platform(both, "roles-admin", "users-admin")
		expect(t, both, `{types:["user"], platformRole:"support", email:"`+address(supporter)+`"}`, []uuid.UUID{supporter}, supporter)
		_, codes := list(t, licensing, `{types:["user"], platformRole:"support", email:"`+address(supporter)+`"}`)
		require.Equal(t, []string{"FORBIDDEN"}, codes, "the users list privilege does not admit a role roster")
	})

	t.Run("a filtered page carries each face without admin", func(t *testing.T) {
		var email string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, supporter).Scan(&email))
		var page struct {
			Actors struct {
				Edges []struct {
					Node struct {
						ID                  uuid.UUID
						About               struct{ DisplayName string }
						FirstName, LastName string
					}
				}
			}
		}
		require.Empty(t, f.call(t, operator, `query($email:String){actors(filter:{types:["user"], email:$email}, first: 20){
 edges{node{id about{displayName} ... on User{firstName lastName}}}}}`, map[string]any{"email": email}, &page))
		require.Len(t, page.Actors.Edges, 1)
		node := page.Actors.Edges[0].Node
		require.Equal(t, []string{supporter.String(), "Support holder", "Admin", "Reads"},
			[]string{node.ID.String(), node.About.DisplayName, node.FirstName, node.LastName})
	})

	t.Run("platformRole lists that role's holders only", func(t *testing.T) {
		roles := user("Role holders reader")
		platform(roles, "users-admin", "roles-admin")
		page, codes := list(t, roles, `{types:["user"], platformRole:"support"}`)
		require.Empty(t, codes)
		require.Equal(t, []uuid.UUID{supporter}, ids(page))
		_, codes = list(t, operator, `{types:["user"], platformRole:"support"}`)
		require.Equal(t, []string{"FORBIDDEN"}, codes, "the users admin without the role's holders-read privilege")
		_, codes = list(t, roles, `{types:["user"], platformRole:"no-such-role"}`)
		require.Equal(t, []string{"FORBIDDEN"}, codes, "a name that is no role declares no holders-read privilege")
		// The role's holders-read privilege alone admits the list, without the kind's admin list privilege.
		var tester uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,$2,p_created_by=>$3,p_creator_roles=>false)->>'organization_id')::uuid`,
			"tester-"+uuid.NewString()[:8], "Beta tester org", f.admin).Scan(&tester))
		platform(tester, "feature-beta-tester")
		for _, reader := range []string{"roles-admin", "audit-reader"} {
			holder := user("Only " + reader)
			platform(holder, reader)
			page, codes := list(t, holder, `{types:["user"], platformRole:"support"}`)
			require.Empty(t, codes, reader)
			require.Equal(t, []uuid.UUID{supporter}, ids(page))
			page, codes = list(t, holder, `{types:["organization"], platformRole:"feature-beta-tester"}`)
			require.Empty(t, codes, reader)
			require.Equal(t, []uuid.UUID{tester}, ids(page))
		}
		page, codes = list(t, operator, `{types:["organization"], platformRole:"feature-beta-tester"}`)
		require.Empty(t, codes, "the users admin reads feature role holders")
		require.Equal(t, []uuid.UUID{tester}, ids(page))
		_, codes = list(t, plain, `{types:["organization"], platformRole:"feature-beta-tester"}`)
		require.Equal(t, []string{"FORBIDDEN"}, codes)
	})

	t.Run("canAcceptTransfer filters before paging", func(t *testing.T) {
		for i := range 25 {
			holder := user(fmt.Sprintf("Transfer target %02d", i))
			var account uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, holder).Scan(&account))
			hold(operator, account, "admin")
		}
		page, codes := list(t, operator, `{types:["user"], canAcceptTransfer:true}`)
		require.Empty(t, codes)
		require.Len(t, page.Actors.Edges, 20, "a page of 20 stays 20")
		require.Equal(t, 26, *page.Actors.TotalCount, "the 25 accounts it administers and its own")
		var after *string
		for _, want := range []int{20, 6, 0} { // the total is the eligible set's, whatever the cursor
			var walked struct {
				Actors struct {
					TotalCount *int
					Edges      []struct{ Node struct{ ID uuid.UUID } }
					PageInfo   struct{ EndCursor *string }
				}
			}
			require.Empty(t, f.call(t, operator, `query($after:String){actors(filter:{types:["user"], canAcceptTransfer:true}, first: 20, after: $after){
 totalCount edges{node{id}} pageInfo{endCursor}}}`, map[string]any{"after": after}, &walked))
			require.Len(t, walked.Actors.Edges, want)
			require.Equal(t, 26, *walked.Actors.TotalCount)
			if walked.Actors.PageInfo.EndCursor != nil {
				after = walked.Actors.PageInfo.EndCursor
			}
		}
		require.LessOrEqual(t, statements(t, operator, `{actors(filter:{types:["user"], canAcceptTransfer:true}, first: 20){edges{node{id}}}}`, nil), 6,
			"budgets.tsv actors 6, mounted")
	})

	t.Run("the organization picker", func(t *testing.T) {
		orgs := make([]uuid.UUID, 0, 3)
		for i := range 3 {
			var org uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,$2,p_created_by=>$3,p_creator_roles=>false)->>'organization_id')::uuid`,
				"pick-"+uuid.NewString()[:8], fmt.Sprintf("Picker org %d", i), f.admin).Scan(&org))
			orgs = append(orgs, org)
		}
		page, codes := list(t, plain, `{types:["organization"], terms:"Picker org"}`)
		require.Empty(t, codes, "the directory admits every kind's terms")
		require.Equal(t, orgs, ids(page))
		all, codes := list(t, plain, `{types:["organization"]}`)
		require.Empty(t, codes, "the ordinary directory, no longer the unmounted listing")
		require.Subset(t, ids(all), orgs, "without terms: the organizations in creation order")
		// each kind's declared directory gate: users under READ_USERS, organizations under none
		anonymous, codes := list(t, entity.AnonymousActorID, `{types:["organization"], terms:"Picker org"}`)
		require.Empty(t, codes, "organizations have no directory gate")
		require.Equal(t, orgs, ids(anonymous))
		_, codes = list(t, entity.AnonymousActorID, `{types:["user"]}`)
		require.Equal(t, []string{"FORBIDDEN"}, codes, "users need READ_USERS on the platform")
	})

	t.Run("inspectAccess", func(t *testing.T) {
		testMountedAccessInspection(t, f, ops, plain, user)
	})
}

func testMountedAccessInspection(t *testing.T, f *documentFixture, ops, plain uuid.UUID, user func(string) uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	const inspect = `mutation NativeAccessInspection($actor:UUID!,$target:UUID!){inspectAccess(actor:$actor,target:$target){
 actor target privileges subjectReason proofs{grantId criterion origin privilege path basePrivilege implicationId}}}`
	audits := func() (n int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='platform_operations' AND action='inspect-access'`).Scan(&n))
		return n
	}
	var result struct{ InspectAccess model.AccessInspection }
	before := audits()
	member := map[string]any{"actor": f.member, "target": f.space}
	require.Empty(t, f.call(t, ops, inspect, member, &result))
	var expected []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT d.privilege::text FROM authz_native_check(authz_subject_of($1,$1),ARRAY(
 SELECT ROW($2::uuid,p)::authz_demand FROM unnest(enum_range(NULL::authz_privilege)) p ORDER BY p),false) d WHERE d.allowed ORDER BY 1)`,
		f.member, f.space).Scan(&expected))
	require.NotEmpty(t, expected)
	require.Equal(t, expected, result.InspectAccess.Privileges)
	require.Nil(t, result.InspectAccess.SubjectReason)
	answered := make(map[string]bool)
	for _, proof := range result.InspectAccess.Proofs {
		answered[proof.Privilege] = true
		require.Positive(t, proof.GrantID)
		require.Positive(t, proof.Criterion)
		require.NotEmpty(t, proof.Path)
		require.Equal(t, proof.Origin, proof.Path[0])
		require.Equal(t, f.space, proof.Path[len(proof.Path)-1])
	}
	require.Len(t, answered, len(expected))
	for _, privilege := range expected {
		require.True(t, answered[privilege], privilege)
	}
	require.Equal(t, before+1, audits())

	require.Empty(t, f.call(t, ops, inspect, map[string]any{"actor": plain, "target": f.space}, &result))
	require.Nil(t, result.InspectAccess.SubjectReason)
	require.NotContains(t, result.InspectAccess.Privileges, "UPDATE")
	for _, proof := range result.InspectAccess.Proofs {
		require.NotEqual(t, "UPDATE", proof.Privilege)
	}

	before = audits()
	for _, ids := range []map[string]any{member, {"actor": uuid.New(), "target": uuid.New()}} {
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, plain, inspect, ids, &result), "admission before validation")
	}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, ops, inspect, map[string]any{"actor": uuid.New(), "target": f.space}, &result))
	require.Equal(t, []string{"VALIDATION"}, f.call(t, ops, inspect, map[string]any{"actor": f.member, "target": uuid.New()}, &result))
	require.Equal(t, before, audits(), "no refusal writes an audit row")
	parked := user("Parked subject")
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error { // parked as the core actor, its parking executor
		if _, err := tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.coreActor.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,retained)
 SELECT u.id,'user','kept',now(),$2,(to_jsonb(u)-ARRAY['id','verified_by'])||jsonb_build_object('handle',e.handle)
 FROM "user" u JOIN entity e ON e.id=u.id WHERE u.id=$1`, parked, f.coreActor); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1`, parked); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor' WHERE id=$1`, parked); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM "user" WHERE id=$1`, parked)
		return err
	}))
	agentWithStatus := func(status string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `WITH vc AS (
 SELECT create_entity_with_profile('virtual_contributor',(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),
 $2 || '-vc','Test VC',NULL,NULL,$1) AS id
) INSERT INTO agent(id,kind,status,entity_type) SELECT id,'vc',$2,'virtual_contributor' FROM vc RETURNING id`, plain, status).Scan(&id))
		return id
	}
	inactive := agentWithStatus("disabled")
	for _, subject := range []struct {
		id     uuid.UUID
		reason model.AccessInspectionReason
	}{{parked, model.AccessInspectionReasonParked}, {inactive, model.AccessInspectionReasonInactive}} {
		var rows int
		var refusal *pgconn.PgError
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM authz_native_check(authz_subject_row($1),'{}'::authz_demand[],true)`, subject.id).Scan(&rows)
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, "42501", refusal.Code)
		require.Empty(t, f.call(t, ops, inspect, map[string]any{"actor": subject.id, "target": f.space}, &result))
		require.Equal(t, &subject.reason, result.InspectAccess.SubjectReason)
		require.NotNil(t, result.InspectAccess.Privileges)
		require.NotNil(t, result.InspectAccess.Proofs)
		require.Empty(t, result.InspectAccess.Privileges)
		require.Empty(t, result.InspectAccess.Proofs)
	}
	require.Equal(t, before+2, audits())

	// A newly non-live declaration must not inherit the meaning of disabled.
	_, err := f.pool.Exec(ctx, `UPDATE lifecycle_state SET principal=false WHERE kind='agent' AND state='failed'`)
	require.NoError(t, err)
	f.serving.Reset() // The native registry is built once per backend.
	require.Equal(t, []string{"INTERNAL"}, f.call(t, ops, inspect,
		map[string]any{"actor": agentWithStatus("failed"), "target": f.space}, &result))
	require.Equal(t, before+2, audits(), "unmapped state is not a successful inspection")

	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for i := range samples {
		start := time.Now()
		response := f.graphql(t, ctx, ops, inspect, member)
		var answer struct {
			Errors     []json.RawMessage
			Extensions struct {
				SQL int `json:"sqlQueries"`
			}
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors)
		samples[i] = testkit.BudgetSample{SQLQueries: answer.Extensions.SQL, Elapsed: time.Since(start)}
	}
	testkit.AssertBudget(t, inspect, "native inspection with proofs", samples)
}

// client-web documents at the fold pin 96d855fcb (full-line comments dropped), each operation sent with only the fragments
// it uses, as the client sends it; files: SpaceCommunityAdmin.v2, MembershipRequests.v2, SpaceCommunity.v2 + SpacePage.v2 +
// NativeSubspaces.v2 (its fragments), SpaceSettingsAccount.v2, CreateSpaceAccount.v2.
const (
	clientSpaceCommunityAdmin = `fragment SpaceCommunityActor on Actor {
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
query SpaceCommunityAdmin($space: UUID!) {
  node(id: $space) {
    id
    entityType
    ... on Space {
      can { invite manageMembers privileges }
    }
  }
  rolePolicies(resource: $space) {
    role
    actorType
    minHolders
    maxHolders
    holders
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
}
query SpaceCommunityInviteTarget($space: UUID!) {
  node(id: $space) {
    id
    entityType
    ... on Space {
      about { displayName }
    }
  }
}
query SpaceCommunityCandidates(
  $space: UUID!
  $role: String!
  $entry: CandidateEntry!
  $actorType: String
  $terms: String
  $first: Int!
  $after: String
) {
  candidates(resource: $space, role: $role, entry: $entry, actorType: $actorType, terms: $terms, first: $first, after: $after) {
    edges {
      node {
        id
        actorType
        url
        about {
          displayName
          description
          location
          avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
        }
        ... on Agent {
          keywords
        }
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}
mutation SetSpaceCommunityRoles($space: UUID!, $actor: UUID!, $roles: [String!]!) {
  setRoles(resource: $space, actor: $actor, roles: $roles) {
    node { id }
  }
}
mutation InviteToSpaceCommunity($space: UUID!, $input: InviteInput!) {
  invite(resource: $space, input: $input) {
    actor
    email
    outcome
    noOrganizationAdmin
    request { id }
  }
}`
	clientMembershipRequests = `mutation JoinSpace($actor: UUID!, $space: UUID!) {
  joinSpace(actor: $actor, space: $space) { node { id } }
}
mutation JoinOrganization($actor: UUID!, $organization: UUID!) {
  joinOrganization(actor: $actor, organization: $organization) { node { id } }
}
mutation SubmitMembershipApplication($actor: UUID!, $target: UUID!, $answers: JSON!) {
  apply(actor: $actor, target: $target, answers: $answers) { request { id state } }
}
mutation SetPlatformRoles($actor: UUID!, $roles: [String!]!) {
  setPlatformRoles(actor: $actor, roles: $roles) { id about { displayName } }
}
fragment MembershipRequestRow on MembershipRequest {
  id
  direction
  state
  roles
  email
  message
  answers
  createdAt
  decidedAt
  availableEvents
  actor {
    id
    actorType
    url
    about {
      displayName
      location
      avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
    }
  }
}
query MembershipRequests($resource: UUID!, $first: Int!, $after: String) {
  requests(resource: $resource, first: $first, after: $after) {
    edges {
      node {
        ...MembershipRequestRow
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}
mutation RespondToMembershipRequest($id: UUID!, $event: String!) {
  respondToRequest(id: $id, event: $event) {
    request {
      id
      state
      availableEvents
    }
  }
}
mutation ResendMembershipInvitation($id: UUID!) {
  resendInvitation(id: $id) {
    id
  }
}`
	clientSpacePage = `query SpaceCommunity($space: UUID!, $first: Int!, $after: String) {
  members(resource: $space, first: $first, after: $after) {
    edges {
      cursor
      node {
        id
        roles
        joinedAt
        actor {
          ...ActorIdentity
          about { location description }
          ... on User { skills keywords }
          ... on Organization { tags }
        }
      }
    }
    pageInfo { hasNextPage endCursor }
    totalCount
  }
}
query SpacePage($space: UUID!, $withSpace: Boolean!) {
  ...SpacePageRoots
}
query SpaceStorage($space: UUID!) {
  node(id: $space) { id ...SpaceUploadSettings }
}
fragment SpaceUploadSettings on Space {
  storage { maxFileSize allowedMimeTypes can { upload } }
}
query SpacePageWithPost($space: UUID!, $withSpace: Boolean!, $post: UUID!) {
  ...SpacePageRoots
  post: node(id: $post) { id entityType ...PostDetail }
}
query SpaceTree($space: UUID!, $treeFirst: Int!, $after: String) {
  tree: subtree(
    root: $space
    maxDepth: 2
    types: ["post", "space"]
    stopAt: ["space", "template"]
    first: $treeFirst
    after: $after
  ) {
    edges {
      cursor
      node {
        id
        entityType
        ...PostCard
        ...NativeSubspaceCard
        ... on Space { subspaceSortOrder: sortOrder }
      }
    }
    pageInfo { hasNextPage endCursor }
    totalCount
  }
}
query SpaceVirtualContributors($space: UUID!, $membersFirst: Int!, $after: String) {
  members(resource: $space, actorType: "virtual_contributor", first: $membersFirst, after: $after) {
    edges { cursor node { id actor { ...ActorIdentity } } }
    pageInfo { hasNextPage endCursor }
  }
}
fragment SpacePageRoots on Query {
  node(id: $space) @include(if: $withSpace) { id entityType ...SpaceDocument }
}
fragment ActorIdentity on Actor {
  id
  actorType
  url
  about { displayName avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value } }
}
fragment LeadFace on Actor {
  ...ActorIdentity
  about { location }
}
fragment ContributorCard on Actor {
  ...ActorIdentity
  about { tagline location }
  ... on User { skills keywords }
  ... on Organization { tags associateCount website }
}
fragment SpaceDocument on Space {
  id
  handle
  url
  depth
  status
  createdAt
  tags
  isContentPublic
  settings
  videoCallUrl
  memberCount
  ...SpaceUploadSettings
  about {
    displayName
    tagline
    description
    location
    avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
    banner: facets(namespace: "profile", names: ["banner"]) { namespace name value }
    card: facets(namespace: "profile", names: ["card"]) { namespace name value }
    facets(namespace: "core") { namespace name value }
  }
  guidelines
  applicationForm
  host { ...LeadFace account { id } }
  leads { ...LeadFace }
  stages { id name description sortOrder settings }
  currentStage { id }
  membership { roles status request { id state direction message createdAt createdBy { ...ActorIdentity } } }
  parent { id url can { join apply } membership { status } }
  entitlements { name }
  can {
    read
    update
    delete
    archive
    createPost
    createSubspace
    createDocument
    invite
    manageMembers
    manageTemplates
    upload
    readActivity
    saveAsTemplate
    join
    apply
  }
}
fragment ResponseCard on Post {
  id
  url
  contentKind
  createdAt
  tags
  sortOrder
  stage { id }
  about { displayName description }
  links { id title description uri file { id url } sortOrder }
  author { ...ActorIdentity }
  room { id messageCount }
  can { update delete moveTask }
  content {
    __typename
    ... on DocumentContent { document { id docType preview { url } about { displayName } } }
    ... on LinkContent { link { id uri title description file { id url } } }
  }
}
fragment PostBody on Post {
  id
  url
  handle
  sortOrder
  postStatus: status
  contentKind
  createdAt
  publishedAt
  tags
  commentsEnabled
  responseKind
  responsePolicy
  responseDefaults
  responseCount
  stage { id }
  about { displayName description }
  links { id title description uri file { id url } sortOrder }
  author { ...ActorIdentity }
  publishedBy { ...ActorIdentity }
  room { id messageCount }
  can { read update delete respond comment move moveTask manageColumns }
  content {
    __typename
    ... on DocumentContent {
      document { id docType url preview { url } about { displayName } can { read edit } }
    }
    ... on LinkContent { link { id uri title description file { id url } } }
    ... on GalleryContent { images { alt file { id url mime } } }
    ... on PollContent {
      question
      status
      deadline
      settings
      totalVotes
      myVotes
      options { id value sortOrder votes percentage mine voters { ...ActorIdentity } }
    }
    ... on EventContent {
      startsAt
      endsAt
      startsOn
      endsOn
      allDay
      timezone
      location
      type
      rollUp
      calendarLinks { provider url }
    }
    ... on ContributorsContent { settings counts { type count } contributors { ...ContributorCard } }
    ... on SpacesContent {
      settings
      hasHiddenSpaces
      spaces {
        id
        url
        pinned
        status
        isContentPublic
        tags
        membership { status }
        about { displayName tagline description avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
          card: facets(namespace: "profile", names: ["card"]) { namespace name value } }
        leads { ...ActorIdentity }
      }
    }
    ... on FormContent { questions responseCount myResponseCount }
    ... on FormResponseContent { answers }
    ... on TaskBoardContent { columns { id name sortOrder } tasks { ...ResponseCard } }
  }
}
fragment PostCard on Post {
  ...PostBody
  parentPost { id }
}
fragment PostDetail on Post {
  ...PostBody
  parentPost { id url }
}
fragment NativeSpaceCard on Space {
  id
  url
  status
  isContentPublic
  tags
  about {
    displayName
    tagline
    avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
    card: facets(namespace: "profile", names: ["card"]) { namespace name value }
  }
  leads {
    id
    actorType
    about {
      displayName
      avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
    }
  }
}
fragment NativeSubspaceCard on Space {
  ...NativeSpaceCard
  pinned
  membership { roles }
  can { read }
}
query NativeSubspaces($root: UUID!, $first: Int!, $after: String) {
  node(id: $root) {
    id
    entityType
    ... on Space {
      settings
    }
  }
  spaces(filter: { parent: $root, kind: SPACE }, first: $first, after: $after) {
    edges {
      cursor
      node { ...NativeSubspaceCard }
    }
    pageInfo { hasNextPage endCursor }
    totalCount
  }
}`
	clientSpaceSettingsAccount = `query SpaceSettingsAccount($id: UUID!) {
  node(id: $id) {
    id
    entityType
    ... on Space {
      url
      status
      host {
        id
        actorType
        about {
          displayName
          avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
        }
      }
      planAssignments {
        id
        expiresAt
        plan {
          id
          name
          scope
          sortOrder
        }
      }
      can {
        delete
      }
    }
  }
}`
	clientCreateSpaceAccount = `fragment CreateSpaceAccount on AccountSummary {
  id
  canCreate { kind allowed reason byEntitlement { name allowed } }
}
query CreateSpaceViewerAccount {
  viewer { id account { ...CreateSpaceAccount } }
}
query CreateSpaceOrganizationAccount($organization: UUID!) {
  node(id: $organization) { id ... on Organization { account { ...CreateSpaceAccount } } }
}
query CreateSpacePlans {
  plans(scope: SPACE) { id name sortOrder enabled entitlements { name } }
  config { entitlementCatalog { name effectiveEntitlement creationKinds { entityType kind } } }
}`
)

// clientOperation is one operation of a client document with only the fragments it reaches, as the client sends it.
func clientOperation(t *testing.T, document, name string) string {
	t.Helper()
	doc, err := parser.ParseQuery(&ast.Source{Input: document})
	require.NoError(t, err)
	op := doc.Operations.ForName(name)
	require.NotNil(t, op, name)
	used := map[string]bool{}
	var walk func(ast.SelectionSet)
	walk = func(set ast.SelectionSet) {
		for _, selection := range set {
			switch s := selection.(type) {
			case *ast.Field:
				walk(s.SelectionSet)
			case *ast.InlineFragment:
				walk(s.SelectionSet)
			case *ast.FragmentSpread:
				if !used[s.Name] {
					used[s.Name] = true
					walk(doc.Fragments.ForName(s.Name).SelectionSet)
				}
			}
		}
	}
	walk(op.SelectionSet)
	out := &ast.QueryDocument{Operations: ast.OperationList{op}}
	for _, fragment := range doc.Fragments {
		if used[fragment.Name] {
			out.Fragments = append(out.Fragments, fragment)
		}
	}
	var text strings.Builder
	formatter.NewFormatter(&text).FormatQueryDocument(out)
	return text.String()
}

// TestCreditedNativeDocumentsInCore: the reads behind the
// native pages, each client operation run verbatim through core's handler as the fixture entitled to it and once as a
// caller without the privilege, SpaceCommunityAdmin's SpaceCan.privileges (the verdict-set projection) included.
func TestCreditedNativeDocumentsInCore(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	run := func(t *testing.T, caller uuid.UUID, document, operation string, variables map[string]any) (map[string]any, []string) {
		t.Helper()
		var data map[string]any
		codes := f.call(t, caller, clientOperation(t, document, operation), variables, &data)
		return data, codes
	}
	user := func(name string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Credited','Reads',$2)->>'user_id')::uuid`,
			uuid.NewString()+"@example.test", name).Scan(&id))
		return id
	}
	var public uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Credited public','{"allow_subspaces":false,
 "allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,
 "visibility":"active"}',(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "credited-"+uuid.NewString()[:8], f.admin).Scan(&public))
	lead, member := user("Credited lead"), user("Credited member")
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$3,'member'),($1,$3,'lead'),($2,$3,'member')`, lead, member, public)
	require.NoError(t, err)

	t.Run("space community admin", func(t *testing.T) {
		// SpaceCommunityAdmin: the admitted space admin holds INVITE, a member does not; both read
		// the space's role policies under the space's READ
		for name, caller := range map[string]uuid.UUID{"admin": f.admin, "member": f.member} {
			data, codes := run(t, caller, clientSpaceCommunityAdmin, "SpaceCommunityAdmin", map[string]any{"space": f.space})
			require.Empty(t, codes, name)
			can := data["node"].(map[string]any)["can"].(map[string]any)
			admitted := name == "admin"
			require.Equal(t, admitted, can["invite"], name)
			require.Equal(t, admitted, can["manageMembers"], name)
			require.Equal(t, admitted, slices.Contains(can["privileges"].([]any), any("INVITE")), name)
			require.NotEmpty(t, data["rolePolicies"], name)
		}
		_, codes := run(t, f.admin, clientSpaceCommunityAdmin, "SpaceCommunityMembers", map[string]any{"space": f.space, "first": 500})
		require.Empty(t, codes)
		_, codes = run(t, f.admin, clientSpaceCommunityAdmin, "SpaceCommunityInviteTarget", map[string]any{"space": f.space})
		require.Empty(t, codes)
		candidates := map[string]any{"space": f.space, "role": "member", "entry": "INVITE", "first": 20}
		_, codes = run(t, f.admin, clientSpaceCommunityAdmin, "SpaceCommunityCandidates", candidates)
		require.Empty(t, codes)
		_, codes = run(t, f.member, clientSpaceCommunityAdmin, "SpaceCommunityCandidates", candidates)
		require.Equal(t, []string{"FORBIDDEN"}, codes, "a member without INVITE gets the refusal")
		_, codes = run(t, f.outsider, clientSpaceCommunityAdmin, "SpaceCommunityMembers", map[string]any{"space": f.space, "first": 500})
		require.Equal(t, []string{"FORBIDDEN"}, codes, "an outsider is refused the private roster")
	})

	t.Run("membership requests", func(t *testing.T) {
		_, codes := run(t, f.admin, clientMembershipRequests, "MembershipRequests", map[string]any{"resource": f.space, "first": 20})
		require.Empty(t, codes)
		_, codes = run(t, f.outsider, clientMembershipRequests, "MembershipRequests", map[string]any{"resource": f.space, "first": 20})
		require.Equal(t, []string{"NOT_FOUND"}, codes, "the private space is masked")
	})

	t.Run("space page and community", func(t *testing.T) {
		for name, caller := range map[string]uuid.UUID{"member": member, "anonymous": entity.AnonymousActorID} {
			data, codes := run(t, caller, clientSpacePage, "SpacePage", map[string]any{"space": public, "withSpace": true})
			require.Empty(t, codes, name)
			node := data["node"].(map[string]any)
			storage, codes := run(t, caller, clientSpacePage, "SpaceStorage", map[string]any{"space": public})
			require.Empty(t, codes, name)
			require.Contains(t, node, "storage")
			require.Equal(t, storage["node"].(map[string]any)["storage"], node["storage"])
			var direct int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(DISTINCT actor_id) FROM credential WHERE resource_id=$1 AND role::text='member'
 AND (expires_at IS NULL OR expires_at>now())`, public).Scan(&direct))
			require.EqualValues(t, direct, node["memberCount"], "the space's direct members (live member credentials)")
			var want []string
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(actor_id::text ORDER BY actor_id) FROM credential WHERE resource_id=$1
 AND role::text='lead' AND (expires_at IS NULL OR expires_at>now())`, public).Scan(&want))
			got := []string{}
			for _, face := range node["leads"].([]any) {
				got = append(got, face.(map[string]any)["id"].(string))
			}
			require.ElementsMatch(t, want, got, "each lead's face")
			require.Contains(t, got, lead.String())
			community, codes := run(t, caller, clientSpacePage, "SpaceCommunity", map[string]any{"space": public, "first": 500})
			require.Empty(t, codes, name)
			require.NotEmpty(t, community["members"].(map[string]any)["edges"], name)
		}
	})

	t.Run("members of the platform by holder family", func(t *testing.T) {
		platform := uuid.MustParse("00000000-0000-0000-0000-000000000001")
		hold := func(actor uuid.UUID, roles ...string) {
			for _, role := range roles {
				_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3::text::public.authz_credential_role)`, actor, platform, role)
				require.NoError(t, err)
			}
		}
		supporter, tester := user("Platform role holder"), user("Feature role holder")
		hold(supporter, "support")
		hold(tester, "feature-beta-tester")
		roleReader, featureReader, reader := user("Role holders reader"), user("Feature holders reader"), user("Platform reader")
		hold(roleReader, "roles-admin")
		hold(featureReader, "users-admin")
		hold(reader, "content-full-access")
		const members = `query($role:String){members(resource:"00000000-0000-0000-0000-000000000001",role:$role,first:500){edges{node{roles actor{id}}}}}`
		holders := func(t *testing.T, caller uuid.UUID, role *string) (map[uuid.UUID][]string, []string) {
			t.Helper()
			var data struct {
				Members struct {
					Edges []struct {
						Node struct {
							Roles []string
							Actor struct{ ID uuid.UUID }
						}
					}
				}
			}
			codes := f.call(t, caller, members, map[string]any{"role": role}, &data)
			out := map[uuid.UUID][]string{}
			for _, edge := range data.Members.Edges {
				out[edge.Node.Actor.ID] = edge.Node.Roles
			}
			return out, codes
		}
		seen, codes := holders(t, roleReader, nil)
		require.Empty(t, codes)
		require.Contains(t, seen[supporter], "support", "PLATFORM_ROLE_HOLDERS_READ (roles-admin) shows the platform roles")
		require.Contains(t, seen[tester], "feature-beta-tester", "and, as seeded, the feature roles")
		seen, codes = holders(t, featureReader, nil)
		require.Empty(t, codes)
		require.Contains(t, seen[tester], "feature-beta-tester", "FEATURE_ROLE_HOLDERS_READ (users-admin) shows the feature roles")
		require.NotContains(t, seen, supporter, "and masks the platform roles it lacks the grant for")
		seen, codes = holders(t, reader, nil)
		require.Empty(t, codes)
		require.Empty(t, seen, "platform READ alone masks both families")
		role := "support"
		seen, codes = holders(t, reader, &role)
		require.Empty(t, codes, "a role of a masked family is an empty connection, not a refusal")
		require.Empty(t, seen)
		_, codes = holders(t, f.outsider, nil)
		require.Equal(t, []string{"FORBIDDEN"}, codes, "the root needs platform READ")
	})

	t.Run("space settings account", func(t *testing.T) {
		_, codes := run(t, f.admin, clientSpaceSettingsAccount, "SpaceSettingsAccount", map[string]any{"id": public})
		require.Empty(t, codes)
		data, codes := run(t, member, clientSpaceSettingsAccount, "SpaceSettingsAccount", map[string]any{"id": public})
		require.Empty(t, codes)
		require.NotNil(t, data["node"].(map[string]any)["planAssignments"], "a member who loads the space reads its plans")
	})

	t.Run("create space account", func(t *testing.T) {
		data, codes := run(t, f.admin, clientCreateSpaceAccount, "CreateSpaceViewerAccount", nil)
		require.Empty(t, codes)
		require.NotEmpty(t, data["viewer"].(map[string]any)["account"].(map[string]any)["canCreate"], "the owner's account with its creation choices")
		var org uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Credited org',p_created_by=>$2)->>'organization_id')::uuid`,
			"credited-org-"+uuid.NewString()[:8], f.admin).Scan(&org))
		data, codes = run(t, f.admin, clientCreateSpaceAccount, "CreateSpaceOrganizationAccount", map[string]any{"organization": org})
		require.Empty(t, codes)
		require.NotNil(t, data["node"].(map[string]any)["account"], "the organization's owner reads its account")
		data, codes = run(t, f.outsider, clientCreateSpaceAccount, "CreateSpaceOrganizationAccount", map[string]any{"organization": org})
		require.Empty(t, codes)
		require.Nil(t, data["node"].(map[string]any)["account"], "an outsider gets no account")
		// the plans and the public config's entitlement catalogue, through core's wiring with its public config loaded
		cfg := &config.Config{}
		cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
		cfg.Public.Boot.AuthProviders = []string{}
		cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
		cfg.Public.Boot.Storage.MaxFileSize = 1 << 20
		configureCoreNotificationFixture(t, cfg, "")
		store := postgres.NewStore(pgscope.New(f.serving), config.DefaultCorePolicy())
		services, err := buildSpacesServices(ctx, f.serving, store, cfg, zap.NewNop())
		require.NoError(t, err)
		require.NoError(t, services.loadPublicConfig(ctx, store, cfg))
		served := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: cfg},
			Directives: resolver.Directives()}), false, false)
		body, err := json.Marshal(map[string]any{"query": clientOperation(t, clientCreateSpaceAccount, "CreateSpacePlans")})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin}),
			http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		served.ServeHTTP(response, request)
		var plans struct{ Errors []json.RawMessage }
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &plans), response.Body.String())
		require.Empty(t, plans.Errors, response.Body.String())
		data, codes = run(t, entity.AnonymousActorID, clientCreateSpaceAccount, "CreateSpaceViewerAccount", nil)
		require.Empty(t, codes)
		require.Nil(t, data["viewer"].(map[string]any)["account"])
	})
}
