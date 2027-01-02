package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type requestsPage struct {
	Requests struct {
		TotalCount *int
		Edges      []struct {
			Cursor string
			Node   struct {
				ID    uuid.UUID
				Email *string
				Actor *struct{ ID uuid.UUID }
			}
		}
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
	}
}

const requestsPageQuery = `query($resource:UUID,$actor:UUID,$first:Int,$after:String){requests(resource:$resource,actor:$actor,first:$first,after:$after){
 totalCount edges{cursor node{id email actor{id}}} pageInfo{hasNextPage endCursor}}}`

// requests(resource | actor): one keyed page of the requests the viewer
// may READ, newest first, with the readable total on every page; the resource key keeps READ on the resource, the
// actor key takes PLATFORM_USERS_ADMIN; exactly one key.
func TestRequestsPageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitees := make([]uuid.UUID, 0, 22)
	for i := range 22 {
		invitee, _ := inviteUser(t, f.pool, fmt.Sprintf("Invitee %02d", i))
		invitees = append(invitees, invitee)
	}
	f.invite(t, f.admin, map[string]any{"actors": invitees})
	emails := make([]string, 0, 3)
	for i := range 3 {
		emails = append(emails, fmt.Sprintf("email-%d-%s@example.test", i, uuid.NewString()[:6]))
	}
	f.invite(t, f.admin, map[string]any{"emails": emails})
	page := func(t *testing.T, actor uuid.UUID, variables map[string]any) (requestsPage, []string) {
		t.Helper()
		answer := f.do(t, actor, requestsPageQuery, variables)
		codes := make([]string, 0, len(answer.Errors))
		for _, problem := range answer.Errors {
			codes = append(codes, fmt.Sprint(problem.Extensions["code"]))
		}
		var data requestsPage
		if len(answer.Data) > 0 && string(answer.Data) != "null" {
			require.NoError(t, json.Unmarshal(answer.Data, &data))
		}
		return data, codes
	}

	t.Run("the admin walks 25 requests in pages of 10", func(t *testing.T) {
		seen, emailRows := map[uuid.UUID]bool{}, 0
		var after *string
		for range 3 {
			data, codes := page(t, f.admin, map[string]any{"resource": f.space, "first": 10, "after": after})
			require.Empty(t, codes)
			require.Equal(t, 25, *data.Requests.TotalCount, "the readable total on every page")
			for _, edge := range data.Requests.Edges {
				require.False(t, seen[edge.Node.ID], "each request once")
				seen[edge.Node.ID] = true
				if edge.Node.Email != nil {
					require.Nil(t, edge.Node.Actor, "an email invitation names no actor")
					emailRows++
				}
			}
			after = data.Requests.PageInfo.EndCursor
		}
		require.Len(t, seen, 25)
		require.Equal(t, 3, emailRows)
		past, codes := page(t, f.admin, map[string]any{"resource": f.space, "first": 10, "after": after})
		require.Empty(t, codes)
		require.Empty(t, past.Requests.Edges)
		require.False(t, past.Requests.PageInfo.HasNextPage)
		require.Equal(t, 25, *past.Requests.TotalCount, "an empty continuation keeps the total")
		defaulted, _ := page(t, f.admin, map[string]any{"resource": f.space})
		require.Len(t, defaulted.Requests.Edges, 20, "first omitted takes the default 20")
		one := f.do(t, f.admin, `query($resource:UUID){requests(resource:$resource,first:10){edges{node{id actor{id about{displayName}}}}}}`,
			map[string]any{"resource": f.space})
		require.Empty(t, one.Errors)
		require.Equal(t, 2, one.Extensions.SQLControls, "the page, its views and its faces read one snapshot")
		related := f.do(t, f.admin, `query($resource:UUID){requests(resource:$resource,first:30){edges{node{actor{id ... on User{organizations{roles}}}}}}}`,
			map[string]any{"resource": f.space})
		require.Empty(t, related.Errors, "the actors' relation fields ride the root's one relation statement, never the not-built marker")
		require.Equal(t, one.Extensions.SQLQueries+1, related.Extensions.SQLQueries, "one relation statement for every listed actor")
	})

	t.Run("the resource gate masks, the request READ filters", func(t *testing.T) {
		_, codes := page(t, invitees[0], map[string]any{"resource": f.space, "first": 10})
		require.Equal(t, []string{"NOT_FOUND"}, codes, "a party who cannot READ the private space is refused its list, masked")
		var public, account uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&account))
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Public requests',$2::jsonb,$3,$4)`,
			"public-"+uuid.NewString(), strings.Replace(inviteSpaceFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"inherit"`, 1), account, f.admin).Scan(&public))
		visitor, _ := inviteUser(t, f.pool, "Registered visitor")
		data, codes := page(t, visitor, map[string]any{"resource": public, "first": 10})
		require.Empty(t, codes)
		require.Equal(t, 0, *data.Requests.TotalCount)
		require.Empty(t, data.Requests.Edges)
	})

	t.Run("the actor key under PLATFORM_USERS_ADMIN", func(t *testing.T) {
		operator, _ := inviteUser(t, f.pool, "Users operator")
		f.grant(t, operator, entity.PlatformID, "users-admin")
		_, codes := page(t, f.admin, map[string]any{"actor": invitees[1], "first": 10})
		require.Equal(t, []string{"FORBIDDEN"}, codes, "the actor key needs PLATFORM_USERS_ADMIN")
		data, codes := page(t, operator, map[string]any{"actor": invitees[1], "first": 10})
		require.Empty(t, codes, "admitted")
		require.Equal(t, 0, *data.Requests.TotalCount, "each request still needs its own READ, which no seeded row grants a users-admin yet")
		f.grant(t, f.admin, entity.PlatformID, "users-admin")
		var account uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&account))
		resources := map[uuid.UUID]bool{f.space: true}
		for i := range 2 { // two more spaces the admin administers, each inviting the same actor
			var other uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,$2,$3::jsonb,$4,$5)`,
				"other-"+uuid.NewString()[:8], fmt.Sprintf("Other space %d", i), inviteSpaceFacts, account, f.admin).Scan(&other))
			answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": other, "input": map[string]any{"actors": []uuid.UUID{invitees[1]}}})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			resources[other] = true
		}
		var requests struct {
			Requests struct {
				TotalCount int
				Edges      []struct {
					Node struct{ Resource struct{ ID uuid.UUID } }
				}
			}
		}
		answer := f.do(t, f.admin, `query($actor:UUID){requests(actor:$actor,first:10){totalCount edges{node{resource{id}}}}}`, map[string]any{"actor": invitees[1]})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.NoError(t, json.Unmarshal(answer.Data, &requests))
		require.Equal(t, 3, requests.Requests.TotalCount, "the actor's requests the operator may READ, across resources")
		seen := map[uuid.UUID]bool{}
		for _, edge := range requests.Requests.Edges {
			seen[edge.Node.Resource.ID] = true
		}
		require.Equal(t, resources, seen, "one request on each of the three spaces")
	})

	t.Run("exactly one key and a bounded page", func(t *testing.T) {
		for _, variables := range []map[string]any{{"first": 10}, {"resource": f.space, "actor": invitees[1], "first": 10},
			{"resource": f.space, "first": 0}, {"resource": f.space, "first": 10, "after": "not-a-cursor"}} {
			_, codes := page(t, f.admin, variables)
			require.Equal(t, []string{"VALIDATION"}, codes, "%v", variables)
		}
		_, codes := page(t, f.admin, map[string]any{"resource": f.space, "first": 501})
		require.Empty(t, codes, "a page size above the maximum is a full page of it, never refused (#237)")
	})

	t.Run("one snapshot per read scope", func(t *testing.T) { // a request's page, views and faces agree
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
		in := app.RequestPageInput{Resource: &f.space, First: 500, Total: true}
		require.NoError(t, f.store.WithReadScope(ctx, func(ctx context.Context) error {
			_, before, _, _, err := f.store.MembershipRequestsPage(ctx, in)
			require.NoError(t, err)
			late, _ := inviteUser(t, f.pool, "Late invitee")
			f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{late}}) // committed by its own request mid-scope
			_, after, _, _, err := f.store.MembershipRequestsPage(ctx, in)
			require.NoError(t, err)
			require.Equal(t, before, after, "the scope's later statements read its first statement's snapshot")
			return nil
		}))
		data, _ := page(t, f.admin, map[string]any{"resource": f.space, "first": 1})
		require.Equal(t, 26, *data.Requests.TotalCount, "committed, seen by the next request")
	})
}

// A request is listed and counted only when its resource's face is readable too: READ on the request with
// the resource's READ_META refused answers neither an edge nor a count, never a counted row dropped after the page.
func TestRequestsHideUnfacedResources(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Self-listing invitee")
	f.grant(t, invitee, entity.PlatformID, "users-admin")
	f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	count := func() (int, int) {
		answer := f.do(t, invitee, `query($actor:UUID){requests(actor:$actor,first:10){totalCount edges{node{id}}}}`, map[string]any{"actor": invitee})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data struct {
			Requests struct {
				TotalCount int
				Edges      []struct{ Node struct{ ID uuid.UUID } }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		return data.Requests.TotalCount, len(data.Requests.Edges)
	}
	total, edges := count()
	require.Equal(t, []int{1, 1}, []int{total, edges}, "the invitee READs its own invitation and faces the space")
	// isolated: this database withholds READ_META on spaces, granted or implied; the invitation stays READable
	_, err := f.pool.Exec(t.Context(), `DELETE FROM grant_rule WHERE target_type='space' AND privilege='READ_META';
 DELETE FROM implication WHERE target_type='space' AND output='READ_META'`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.serving.Reset()
	total, edges = count()
	require.Equal(t, []int{0, 0}, []int{total, edges}, "decided before the count and the page")
}

func TestRequestsPageDefaultStates(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Requesting organization")
	for role, resource := range map[string]uuid.UUID{"member": f.space, "associate": org} {
		t.Run(role, func(t *testing.T) {
			var visible []uuid.UUID
			for kind, paths := range map[string][][]string{
				"membership_application": {{"new"}, {"new", "approving"}, {"new", "approving", "approved"}, {"new", "rejected"},
					{"new", "rejected", "archived"}, {"new", "cancelled"}},
				"membership_invitation": {{"invited"}, {"invited", "accepting"}, {"invited", "accepting", "accepted"}, {"invited", "rejected"},
					{"invited", "rejected", "archived"}, {"invited", "cancelled"}},
			} {
				for _, path := range paths {
					state := path[len(path)-1]
					actor, _ := inviteUser(t, f.pool, "Actor "+state)
					id := uuid.New()
					_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,$3,$4,NULL,
 ARRAY[$5]::authz_credential_role[],NULL,NULL,NULL,$4,now(),NULL,CASE WHEN $3::authz_entity_kind='membership_invitation' THEN false END)`,
						id, resource, kind, actor, role)
					require.NoError(t, err)
					for _, step := range path[1:] {
						_, err = f.pool.Exec(t.Context(), `WITH changed AS (UPDATE membership_request SET state=$2 WHERE id=$1 RETURNING id)
 UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2)::authz_scalar WHERE entity_id IN (SELECT id FROM changed) AND fact_id='lifecycle_state'`, id, step)
						require.NoError(t, err)
					}
					if state != "archived" && state != "cancelled" {
						visible = append(visible, id)
					}
				}
			}
			answer := f.do(t, f.admin, requestsPageQuery, map[string]any{"resource": resource})
			require.Empty(t, answer.Errors)
			var data requestsPage
			require.NoError(t, json.Unmarshal(answer.Data, &data))
			require.Equal(t, len(visible), *data.Requests.TotalCount)
			got := make([]uuid.UUID, 0, len(data.Requests.Edges))
			for _, edge := range data.Requests.Edges {
				got = append(got, edge.Node.ID)
			}
			require.ElementsMatch(t, visible, got)
		})
	}
}
