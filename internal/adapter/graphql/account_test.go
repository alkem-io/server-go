package graphql_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestHostedVCAccountTabOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	ctx := t.Context()
	var account, agent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&account))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Hosted VC','generic','{}','none',
 p_created_by=>$2)->>'agent_id')::uuid`, account, f.admin).Scan(&agent))

	const document = `query V2UserAccountTab($id: UUID!) {
  node(id: $id) { id ... on User { account { ...AccountTabSummary } } }
}
fragment AccountTabSummary on AccountSummary {
  id
  canCreate { kind allowed reason }
  entitlements { name limit usage }
  hosted {
    spaces { id can { delete } url about { displayName tagline card: facets(namespace:"profile", names:["card"]) { namespace name value } } }
    agents { id can { delete } url about { displayName tagline description avatar: facets(namespace:"profile", names:["avatar"]) { namespace name value } } }
    packs { id can { delete } url about { displayName description avatar: facets(namespace:"profile", names:["avatar"]) { namespace name value } } }
    homepages { id can { delete } url about { displayName description banner: facets(namespace:"profile", names:["banner"]) { namespace name value } } }
  }
}`
	type node struct {
		Account struct {
			Hosted struct {
				Agents []struct {
					ID  uuid.UUID
					Can struct{ Delete *bool }
				}
			}
		}
	}
	check := func(want bool) {
		t.Helper()
		var verdict bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.allowed FROM authz_native_check(authz_subject_of($1,$1),
 ARRAY[ROW($2::uuid,'DELETE')::authz_demand],false) d`, f.admin, agent).Scan(&verdict))
		require.Equal(t, want, verdict)
		answer, _ := f.ask(t, &f.admin, document, map[string]any{"id": f.admin})
		require.Empty(t, answer.Errors)
		agents := nodeOf[node](t, answer).Account.Hosted.Agents
		require.Len(t, agents, 1)
		require.Equal(t, agent, agents[0].ID)
		require.NotNil(t, agents[0].Can.Delete)
		require.Equal(t, verdict, *agents[0].Can.Delete)
		require.Equal(t, 3, answer.Extensions.SQL, "the verdict rides the existing face page")
	}
	check(true)

	// The host can still read this VC after losing the account's DELETE grant.
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'everyone')::authz_scalar
 WHERE entity_id=$1 AND fact_id='who_may_read'`, agent)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, f.admin, account)
	require.NoError(t, err)
	check(false)
}

func TestAccountHostedCatalogueTypesOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	ctx := t.Context()
	var personal, pack, hub, unrelatedPack uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&personal))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,'managed-pack','Managed pack',
	 p_created_by=>$2,p_detail=>'{"listed":false,"discovery_scope":"direct_link"}')`, f.account, f.admin).Scan(&pack))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,'personal-pack','Personal pack',
	 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, personal, f.admin).Scan(&unrelatedPack))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_hub',$1,'managed-hub','Managed hub',
	 p_created_by=>$2,p_detail=>'{"subdomain":"managed-hub","listed":false,"discovery_scope":"own_organization"}')`, f.account, f.admin).Scan(&hub))
	const document = `query($id:UUID!){node(id:$id){
 ... on User {account{hosted{...HostedCatalogues}}}
 ... on Organization {account{hosted{...HostedCatalogues}}}
}}
fragment HostedCatalogues on HostedResources {
 spaces{id}
 packs{__typename id url about{displayName} can{delete}}
 homepages{__typename id url about{displayName} can{delete}}
}`
	type card struct {
		Type  string `json:"__typename"`
		ID    uuid.UUID
		URL   string
		About struct{ DisplayName string }
		Can   struct{ Delete bool }
	}
	type reply struct {
		Node struct {
			Account *struct {
				Hosted struct {
					Spaces           []struct{ ID uuid.UUID }
					Packs, Homepages []card
				}
			}
		}
	}
	read := func(actor, id uuid.UUID) (reply, int) {
		t.Helper()
		answer, _ := f.ask(t, &actor, document, map[string]any{"id": id})
		require.Empty(t, answer.Errors)
		var result reply
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		return result, answer.Extensions.SQL
	}
	org, orgSends := read(f.admin, f.org)
	require.NotNil(t, org.Node.Account)
	organization := org.Node.Account.Hosted
	require.Len(t, organization.Packs, 1)
	require.Equal(t, pack, organization.Packs[0].ID)
	require.Equal(t, "InnovationPack", organization.Packs[0].Type)
	require.Equal(t, "/innovation-packs/managed-pack", organization.Packs[0].URL)
	require.Equal(t, "Managed pack", organization.Packs[0].About.DisplayName)
	require.True(t, organization.Packs[0].Can.Delete)
	require.Len(t, organization.Homepages, 1)
	require.Equal(t, hub, organization.Homepages[0].ID)
	require.Equal(t, "InnovationHub", organization.Homepages[0].Type)
	require.Equal(t, "/hub/managed-hub", organization.Homepages[0].URL)
	require.Equal(t, "Managed hub", organization.Homepages[0].About.DisplayName)
	require.True(t, organization.Homepages[0].Can.Delete)
	for _, space := range organization.Spaces {
		require.NotEqual(t, pack, space.ID)
		require.NotEqual(t, hub, space.ID)
	}
	owner, personalSends := read(f.admin, f.admin)
	require.NotNil(t, owner.Node.Account)
	require.Len(t, owner.Node.Account.Hosted.Packs, 1)
	require.Equal(t, unrelatedPack, owner.Node.Account.Hosted.Packs[0].ID)
	require.Empty(t, owner.Node.Account.Hosted.Homepages)
	require.Equal(t, orgSends, personalSends)
	t.Logf("typed hosted account uses %d SQL sends", orgSends)
	operator, _ := read(f.operator, f.org)
	require.NotNil(t, operator.Node.Account)
	require.Len(t, operator.Node.Account.Hosted.Packs, 1)
	require.Equal(t, pack, operator.Node.Account.Hosted.Packs[0].ID)
	for _, viewer := range []uuid.UUID{f.subject, f.outsider} {
		denied, _ := read(viewer, f.org)
		require.Nil(t, denied.Node.Account)
	}
	const profile = `query($id:UUID!){node(id:$id){
 ... on User {hosted{packs{id}}}
 ... on Organization {hosted{homepages{id}}}
}}`
	for _, id := range []uuid.UUID{f.admin, f.org} {
		answer, _ := f.ask(t, &f.admin, profile, map[string]any{"id": id})
		require.Len(t, answer.Errors, 1)
		require.Equal(t, "UNAVAILABLE", answer.Errors[0].Extensions.Code, "the separate profile reader remains unmounted")
	}
}

// Actor.account on a directory root: the host, canAcceptTransfer as the evaluator answers
// it, hosted and externalSubscriptionLinked on every account face, read by the root's one account statement however many
// faces select it (the per-face read is gone).
func TestAccountFacesOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	ctx := t.Context()
	hosted := f.space(t, "Hosted by the organization", "public")
	const document = `query($ids:[UUID!]){actors(filter:{ids:$ids}){edges{node{id ... on Organization{
 account{id host{id} canAcceptTransfer externalSubscriptionLinked hosted{spaces{id}}}}}}}}`
	type face struct {
		ID      uuid.UUID
		Account *struct {
			ID                         uuid.UUID
			Host                       *struct{ ID uuid.UUID }
			CanAcceptTransfer          bool
			ExternalSubscriptionLinked bool
			Hosted                     struct{ Spaces []struct{ ID uuid.UUID } }
		}
	}
	ask := func(t *testing.T, viewer uuid.UUID, ids ...uuid.UUID) ([]face, int) {
		t.Helper()
		answer, _ := f.ask(t, &viewer, document, map[string]any{"ids": ids})
		require.Empty(t, answer.Errors)
		var data struct {
			Actors struct{ Edges []struct{ Node face } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		faces := make([]face, 0, len(data.Actors.Edges))
		for _, edge := range data.Actors.Edges {
			faces = append(faces, edge.Node)
		}
		return faces, answer.Extensions.SQL
	}
	var transfer bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.allowed FROM authz_native_check(authz_subject_of($1,$1),
 ARRAY[ROW($2::uuid,'TRANSFER_RESOURCE_ACCEPT')::authz_demand],false) d`, f.admin, f.account).Scan(&transfer))

	faces, _ := ask(t, f.admin, f.org)
	require.Len(t, faces, 1)
	account := faces[0].Account
	require.NotNil(t, account, "the organization's admin reads its account")
	require.Equal(t, f.account, account.ID)
	require.NotNil(t, account.Host)
	require.Equal(t, f.org, account.Host.ID, "the host is the account's owning actor")
	require.Equal(t, transfer, account.CanAcceptTransfer, "the evaluator's TRANSFER_RESOURCE_ACCEPT on the account")
	require.False(t, account.ExternalSubscriptionLinked)
	spaces := make([]uuid.UUID, 0, len(account.Hosted.Spaces))
	for _, s := range account.Hosted.Spaces {
		spaces = append(spaces, s.ID)
	}
	require.Contains(t, spaces, hosted, "hosted on an Actor.account face, not only the viewer's")
	outsider, _ := ask(t, f.outsider, f.org)
	require.Nil(t, outsider[0].Account, "an outsider reads no account")

	_, err := f.pool.Exec(ctx, `UPDATE plan_assignment SET external_ref='billing-1' WHERE target_entity_id=$1`, f.account)
	require.NoError(t, err)
	faces, one := ask(t, f.admin, f.org)
	require.True(t, faces[0].Account.ExternalSubscriptionLinked, "an assignment with an external reference")

	ids := make([]uuid.UUID, 0, 10)
	ids = append(ids, f.org)
	for i := range 9 {
		org := f.organization(t, fmt.Sprintf("Batched organization %d", i))
		f.hold(t, f.admin, org, "admin")
		ids = append(ids, org)
	}
	faces, ten := ask(t, f.admin, ids...)
	require.Len(t, faces, 10)
	require.Equal(t, one, ten, "ten account faces cost what one does: one account statement for the root")

	// a face only the page discovers (a space's host): its account id is the page's declared reference; more of it is one
	// account statement after the page
	listed, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Space{host{id ... on Organization{account{id}}}}}}`,
		map[string]any{"id": hosted})
	require.Empty(t, listed.Errors)
	require.Contains(t, string(listed.Data), f.account.String())
	owned, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Space{host{id ... on Organization{account{id planAssignments{id}}}}}}}`,
		map[string]any{"id": hosted})
	require.Empty(t, owned.Errors)
	require.Contains(t, string(owned.Data), `"account":{"id":"`+f.account.String()+`","planAssignments":[{`)

	// a relation target's account rides the root's one account statement, before the page
	related, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}}}}}`,
		map[string]any{"id": f.subject})
	require.Empty(t, related.Errors)
	require.Contains(t, string(related.Data), f.account.String())
	// the root's own account and its targets' accounts are one schedule, before the page: selecting both costs no second
	// account read
	both, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on User{account{id canAcceptTransfer} organizations{organization{id account{id canAcceptTransfer}}}}}}`,
		map[string]any{"id": f.subject})
	require.Empty(t, both.Errors)
	require.Equal(t, related.Extensions.SQL, both.Extensions.SQL, "one account statement per root")
	full, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Organization{associateCount account{hosted{spaces{id}} planAssignments{id}}}}}`,
		map[string]any{"id": f.org})
	require.Empty(t, full.Errors)
	require.Equal(t, 5, full.Extensions.SQL, "db/budgets.tsv node 5: SET, relation rows, account rows, plan assignments, one face page with hosted")

	// the account's host is the face itself, its selected profile leaf read with it
	host, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Organization{account{host{id about{displayName}}}}}}`,
		map[string]any{"id": f.org})
	require.Empty(t, host.Errors)
	require.Contains(t, string(host.Data), `"displayName":"`)
	// an id that is both a root and a relation target keeps the relation's account selection (one account statement)
	for _, ids := range [][]uuid.UUID{{f.org}, {f.org, f.admin}} {
		admins, _ := f.ask(t, &f.admin, `query($ids:[UUID!]){actors(filter:{ids:$ids}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			map[string]any{"ids": ids})
		require.Empty(t, admins.Errors, "%v", ids)
	}
}

// The viewer's own account through both shapes: Viewer.account.host is the viewer's own face,
// and Viewer.actor.account is the same account, read by the viewer's one account statement.
func TestViewerAccountShapesOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	answer, _ := f.ask(t, &f.admin, `{viewer{account{id host{id}}}}`, nil)
	require.Empty(t, answer.Errors)
	var hosted struct {
		Viewer struct {
			Account *struct {
				ID   uuid.UUID
				Host *struct{ ID uuid.UUID }
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &hosted))
	require.NotNil(t, hosted.Viewer.Account)
	require.NotNil(t, hosted.Viewer.Account.Host, "the account's host is the viewer")
	require.Equal(t, f.admin, hosted.Viewer.Account.Host.ID)
	answer, _ = f.ask(t, &f.admin, `{viewer{actor{... on User{account{id canAcceptTransfer}}}}}`, nil)
	require.Empty(t, answer.Errors, "Viewer.actor.account is scheduled with the viewer's account")
	require.Contains(t, string(answer.Data), hosted.Viewer.Account.ID.String())
	for _, document := range []string{ // one additive schedule, in either order, with hosted and plan assignments
		`{viewer{actor{... on User{account{planAssignments{id}}}} account{id hosted{spaces{id}}}}}`,
		`{viewer{account{id hosted{spaces{id}}} actor{... on User{account{planAssignments{id}}}}}}`,
	} {
		answer, _ = f.ask(t, &f.admin, document, nil)
		require.Empty(t, answer.Errors, document)
	}
}

// Actor.account has one additive collector: every mounted probe run against it
// is a row with its viewer, its served values, its exact statement count
// and its account statements (one wherever an account is read), so no later head regresses a proven case; a space's
// host or lead has its account read after the page, under the account's own verdict.
func TestAccountSelectionPathsOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	hosted := f.space(t, "Hosted by the organization", "public")
	second := f.space(t, "Second hosted space", "public") // absent from a page that faces only the first
	target := f.organization(t, "KISS account target selection")
	f.hold(t, f.subject, target, "admin")
	look := func(query string, id uuid.UUID) (value string) {
		require.NoError(t, f.pool.QueryRow(t.Context(), query, id).Scan(&value))
		return value
	}
	accountOf := func(actor uuid.UUID) string {
		return look(`SELECT id::text FROM entity WHERE parent_id=$1 AND entity_type='account'`, actor)
	}
	nameOf := func(id uuid.UUID) string { return look(`SELECT display_name FROM profile WHERE entity_id=$1`, id) }
	var post uuid.UUID // a post the subject authored in the public space (Post.author, a face only the page names)
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,starts_at,timezone,roll_up,published_by)
 VALUES(create_entity_with_profile('post',$1,NULL,'Authored post',NULL,NULL,$2),'event',now(),'UTC',false,$2) RETURNING id`,
		f.public, f.subject).Scan(&post))
	org, subject, space, account := f.org.String(), f.subject.String(), hosted.String(), f.account.String()
	adminAccount, subjectAccount := accountOf(f.admin), accountOf(f.subject)
	orgHost := `"host":{"id":"` + org + `","about":{"displayName":"` + nameOf(f.org) + `"}}`
	adminHost := `"host":{"id":"` + f.admin.String() + `","about":{"displayName":"` + nameOf(f.admin) + `"}}`
	subjectAdmin := `"admins":[{"id":"` + subject + `","account":{"id":"` + subjectAccount + `","canAcceptTransfer":`
	for _, c := range []struct {
		name, document string
		viewer         uuid.UUID
		vars           map[string]any
		sql, accounts  int
		served         []string
		code           string
	}{
		{"root", `{node(id:"` + org + `"){... on Organization{account{id canAcceptTransfer}}}}`, f.admin, nil, 3, 1, []string{account}, ""},
		{"root host face (6c07d5cf5)", `query($id:UUID!){node(id:$id){... on Organization{account{host{id about{displayName}}}}}}`,
			f.admin, map[string]any{"id": f.org}, 3, 1, []string{orgHost}, ""},
		{"root host face and plans", `{node(id:"` + org + `"){... on Organization{account{host{id about{displayName}} planAssignments{id}}}}}`,
			f.admin, nil, 4, 1, []string{orgHost, `"planAssignments":[{`}, ""},
		{"aliases", `{node(id:"` + org + `"){... on Organization{a:account{hosted{spaces{id}}} b:account{planAssignments{id}}}}}`,
			f.admin, nil, 4, 1, []string{space, `"planAssignments":[{`}, ""},
		{"relation, account, hosted and plans on one page (096936cdd)",
			`query($id:UUID!){node(id:$id){... on Organization{associateCount account{hosted{spaces{id}} planAssignments{id}}}}}`,
			f.admin, map[string]any{"id": f.org}, 5, 1, []string{`"associateCount":2`, `{"id":"` + space + `"}`, `"planAssignments":[{`}, ""},
		{"relation target", `{node(id:"` + subject + `"){... on User{organizations{organization{account{id canAcceptTransfer}}}}}}`,
			f.admin, nil, 4, 1, []string{account}, ""},
		{"listed organization account (41fb9b185)",
			`query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 4, 1, []string{`"organization":{"id":"` + org + `","account":{"id":"` + account + `","canAcceptTransfer":`}, ""},
		{"relation admins' account", `{actors(filter:{ids:["` + org + `"]}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			f.admin, nil, 4, 1, []string{`"canAcceptTransfer":`}, ""},
		{"admin a relation target (6c07d5cf5)", `query($ids:[UUID!]){actors(filter:{ids:$ids}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			f.subject, map[string]any{"ids": []uuid.UUID{target}}, 4, 1, []string{subjectAdmin}, ""},
		{"admin both a root and a relation target (6c07d5cf5)", `query($ids:[UUID!]){actors(filter:{ids:$ids}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			f.subject, map[string]any{"ids": []uuid.UUID{target, f.subject}}, 4, 1, []string{subjectAdmin}, ""},
		{"root and relation target on one owner", `{actors(filter:{ids:["` + org + `","` + subject + `"]}){edges{node{
 ... on Organization{account{id canAcceptTransfer}} ... on User{organizations{organization{account{planAssignments{id}}}}}}}}}`,
			f.admin, nil, 5, 1, []string{account, `"planAssignments":[{`}, ""},
		{"host account id by the declared reference", `{node(id:"` + space + `"){... on Space{host{id ... on Organization{account{id}}}}}}`,
			f.admin, nil, 2, 0, []string{account}, ""},
		{"host account beyond its id, after the page", `{node(id:"` + space + `"){... on Space{host{id ... on Organization{account{id planAssignments{id}}}}}}}`,
			f.admin, nil, 4, 1, []string{`"account":{"id":"` + account + `","planAssignments":[{`}, ""},
		{"licensed listed host plans (41fb9b185)",
			`query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{planAssignments{externalRef}}}}}}}`,
			f.operator, map[string]any{"id": hosted}, 4, 1, []string{`"planAssignments":[{"externalRef":`}, ""},
		{"hosted of the root account lists every hosted space", `query($id:UUID!){node(id:$id){... on Organization{account{hosted{spaces{id}}}}}}`,
			f.admin, map[string]any{"id": f.org}, 3, 1, []string{`{"id":"` + space + `"}`, `{"id":"` + second.String() + `"}`}, ""},
		{"hosted of a discovered account is never the page's partial list (0c8fefdab)",
			`query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{id hosted{spaces{id}}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{`"account":null`}, "UNAVAILABLE"}, // hosted is non-null: its error nulls the account
		{"two aliases of a discovered host's account, one demand", `query($id:UUID!){node(id:$id){... on Space{a:host{... on Organization{account{id}}} b:host{... on Organization{account{planAssignments{id}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 4, 1, []string{`"a":{"account":{"id":"` + account + `"}}`, `"planAssignments":[{`}, ""},
		{"a discovered account's host face", `query($id:UUID!){node(id:$id){... on Space{host{id ... on Organization{account{host{id about{displayName}}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{orgHost}, ""},
		{"a post's publisher's account", `{node(id:"` + post.String() + `"){... on Post{publishedBy{id ... on User{account{id}}}}}}`,
			f.subject, nil, 3, 1, []string{`"publishedBy":{"id":"` + subject + `","account":{"id":"` + subjectAccount + `"}}`}, ""},
		{"an owner read before the page whose plans only a late field selects (541aec74e)",
			`query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}} memberships{space{host{id ... on Organization{account{planAssignments{id}}}}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 5, 1, []string{`"canAcceptTransfer":`, `"planAssignments":[{`}, ""},
		{"an owner read before the page without hosted, hosted selected late (541aec74e)",
			`query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}} memberships{space{host{id ... on Organization{account{hosted{spaces{id}}}}}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 4, 1, nil, "UNAVAILABLE"},
		{"resolve: a discovered host's account (541aec74e)", `query($url:String!){resolve(url:$url){state space{host{id ... on Organization{account{id canAcceptTransfer}}}}}}`,
			f.admin, map[string]any{"url": "/" + look(`SELECT handle FROM entity WHERE id=$1`, f.public)}, 3, 1,
			[]string{`"state":"OK"`, `"account":{"id":"` + account + `","canAcceptTransfer":`}, ""},
		{"a discovered account's other fields are served", `query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{id canAcceptTransfer}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{`"account":{"id":"` + account + `","canAcceptTransfer":`}, ""},
		{"subtree connection: a discovered host's account (0c8fefdab)",
			`query($id:UUID!){subtree(root:$id,maxDepth:0,includeRoot:true,first:1){edges{node{... on Space{host{... on Organization{account{id canAcceptTransfer}}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{`"host":{"account":{"id":"` + account + `","canAcceptTransfer":`}, ""},
		{"a relation target's space host account, with the root's own plans (0c8fefdab)",
			`query($id:UUID!){node(id:$id){... on User{account{planAssignments{id}} memberships{space{host{... on Organization{account{id canAcceptTransfer}}}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 6, 2, []string{`"planAssignments":[`, `"host":{"account":{"id":"` + account + `","canAcceptTransfer":`}, ""},
		{"leads' accounts after the page", `{node(id:"` + f.private.String() + `"){... on Space{leads{id ... on User{account{id canAcceptTransfer}} ... on Organization{account{planAssignments{id}}}}}}}`,
			f.admin, nil, 4, 1, []string{`"account":{"id":"` + subjectAccount + `","canAcceptTransfer":`, `"planAssignments":[{`}, ""},
		{"author's account after the page", `{node(id:"` + post.String() + `"){... on Post{author{id ... on User{account{id canAcceptTransfer}}}}}}`,
			f.subject, nil, 3, 1, []string{`"author":{"id":"` + subject + `","account":{"id":"` + subjectAccount + `"`}, ""},
		{"author's account refused", `{node(id:"` + post.String() + `"){... on Post{author{id ... on User{account{id canAcceptTransfer}}}}}}`,
			f.hidden, nil, 2, 0, []string{`"author":{"id":"` + subject + `","account":null}`}, ""},
		{"host account under the face's account-field verdict", `{node(id:"` + space + `"){... on Space{host{id ... on Organization{account{id planAssignments{id}}}}}}}`,
			f.hidden, nil, 2, 0, []string{`"account":null`}, ""},
		{"Viewer.account, its id alone (0d5b018cd)", `{viewer{account{id}}}`, f.admin, nil, 2, 1, []string{`"account":{"id":"` + adminAccount + `"}`}, ""},
		{"Viewer.account host (41fb9b185)", `{viewer{account{host{id}}}}`, f.admin, nil, 3, 1, []string{`"host":{"id":"` + f.admin.String() + `"}`}, ""},
		{"Viewer.account id and host", `{viewer{account{id host{id}}}}`, f.admin, nil, 3, 1, []string{adminAccount, f.admin.String()}, ""},
		{"Viewer.actor account (41fb9b185)", `{viewer{actor{... on User{account{id canAcceptTransfer}}}}}`, f.admin, nil, 3, 1,
			[]string{`"account":{"id":"` + adminAccount + `","canAcceptTransfer":`}, ""},
		{"Viewer.actor plans with Viewer.account (096936cdd)", `{viewer{actor{... on User{account{planAssignments{id}}}} account{id}}}`,
			f.admin, nil, 4, 1, []string{`"planAssignments":[`, `"account":{"id":"` + adminAccount + `"}`}, ""},
		{"Viewer.actor then Viewer.account with host face", `{viewer{actor{... on User{account{planAssignments{id}}}} account{id host{id about{displayName}}}}}`,
			f.admin, nil, 4, 1, []string{`"planAssignments":[`, adminHost}, ""},
		{"Viewer.account then Viewer.actor", `{viewer{account{id hosted{spaces{id}}} actor{... on User{account{planAssignments{id}}}}}}`,
			f.admin, nil, 4, 1, []string{`"planAssignments":[`, `"hosted":{`}, ""},
		{"Viewer.account across a fragment (0d5b018cd)",
			`{viewer{account{id canAcceptTransfer} ...Host}} fragment Host on Viewer { account { host { id about{displayName} } } }`,
			f.admin, nil, 3, 1, []string{`"id":"` + adminAccount + `","canAcceptTransfer":`, adminHost}, ""},
	} {
		before := f.trace.accountReads.Load()
		answer, _ := f.ask(t, &c.viewer, c.document, c.vars)
		if c.code != "" {
			require.NotEmpty(t, answer.Errors, c.name)
			for _, e := range answer.Errors { // the owner-hosted marker, at each listed account's hosted
				require.Equal(t, c.code, e.Extensions.Code, c.name)
				require.Contains(t, fmt.Sprint(e.Path), "account hosted", c.name)
			}
		} else {
			require.Empty(t, answer.Errors, c.name)
		}
		for _, value := range c.served {
			require.Contains(t, string(answer.Data), value, c.name)
		}
		require.Equal(t, c.sql, answer.Extensions.SQL, "%s: statements", c.name)
		require.Equal(t, int64(2*c.accounts), f.trace.accountReads.Load()-before, "%s: account statements (ask runs it twice)", c.name)
	}

	mixed, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on User{account{planAssignments{id}} memberships{space{id host{... on Organization{account{id}}}}}}}}`,
		map[string]any{"id": f.admin})
	require.Empty(t, mixed.Errors)
	require.NotContains(t, string(mixed.Data), `"host":null`, "every membership space's host is served")

	// the account demand stays with the field that selected it: of a space's host (selected) and leads (id only), only
	// the host's account is read
	f.ask(t, &f.operator, `query($id:UUID!){node(id:$id){... on Space{host{id ... on Organization{account{id canAcceptTransfer}}} leads{id}}}}`,
		map[string]any{"id": f.private})
	require.Equal(t, []uuid.UUID{f.org}, *f.trace.accountOwners.Load(), "only the host's account")

	// the account's own verdict: with User.account declared under READ, the second associate reads the author's account
	// field, and the one after-page statement answers it under the account's verdicts (READ held, TRANSFER_RESOURCE_ACCEPT not)
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_config SET read_field_privileges=ARRAY(
 SELECT ROW(p.field,CASE WHEN p.field='account' THEN 'READ' ELSE p.privilege END)::authz_read_field_privilege FROM unnest(read_field_privileges) p)
 WHERE entity_type='user'`)
	require.NoError(t, err)
	before := f.trace.accountReads.Load()
	refused, _ := f.ask(t, &f.hidden, `{node(id:"`+post.String()+`"){... on Post{author{id ... on User{account{id canAcceptTransfer}}}}}}`, nil)
	require.Empty(t, refused.Errors)
	require.Contains(t, string(refused.Data), `"author":{"id":"`+subject+`","account":{"id":"`+subjectAccount+`","canAcceptTransfer":false}}`)
	require.Equal(t, 3, refused.Extensions.SQL)
	require.Equal(t, int64(2), f.trace.accountReads.Load()-before, "one account statement (ask runs it twice)")
}

// The account demand stays with the relation field that selected it: of an
// organization's admin and owner, only the admin's account is read when only admins selects account.
func TestAccountOwnersByRelationOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	org := f.organization(t, "KISS disjoint relation paths")
	f.hold(t, f.subject, org, "admin")
	f.hold(t, f.hidden, org, "owner")
	answer, _ := f.ask(t, &f.operator, `query($id:UUID!){node(id:$id){... on Organization{admins{id account{id canAcceptTransfer}} owners{id}}}}`,
		map[string]any{"id": org})
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), `"admins":[{"id":"`+f.subject.String()+`","account":{"id":"`)
	require.Contains(t, string(answer.Data), `"owners":[{"id":"`+f.hidden.String()+`"}]`)
	require.Equal(t, 4, answer.Extensions.SQL)
	require.Equal(t, []uuid.UUID{f.subject}, *f.trace.accountOwners.Load(), "only the admin's account is read")
}

// A request's creator is a face only the page names (Space.membership.request.createdBy): its account is the one
// after-page statement for a viewer holding User.account's verdict on the creator (READ_USER_PII,
// here through users-admin), and null with no account statement for the invitee who does not hold it.
func TestRequestCreatorAccountOverHTTP(t *testing.T) {
	f := newInviteFixture(t)
	child := f.subspace(t)
	invitee, _ := inviteUser(t, f.pool, "Creator Invitee")
	f.grant(t, invitee, f.space, "member")
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inherit')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, child)
	require.NoError(t, err)
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": child, "input": map[string]any{
		"actors": []uuid.UUID{invitee}, "roles": []string{"member"}, "message": "Join us"}})
	require.Empty(t, invited.Errors)
	var adminAccount uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&adminAccount))
	const query = `query($id: UUID!) { node(id: $id) { ... on Space {
	  membership { request { id createdBy { id ... on User { account { id canAcceptTransfer } } } } } } } }`
	ask := func() (gqlAnswer, int) {
		t.Helper()
		require.Empty(t, f.do(t, invitee, query, map[string]any{"id": child}).Errors) // warm
		counter := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = counter
		answer := f.do(t, invitee, query, map[string]any{"id": child})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%+v", answer)
		return answer, counter.names["ReadActorAccounts"]
	}
	refused, reads := ask()
	require.Contains(t, string(refused.Data), `"createdBy":{"id":"`+f.admin.String()+`","account":null}`)
	require.Zero(t, reads, "the creator's account field verdict refuses before any account statement")
	refusedSQL := refused.Extensions.SQLQueries

	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, invitee)
	require.NoError(t, err)
	served, reads := ask()
	require.Contains(t, string(served.Data), `"createdBy":{"id":"`+f.admin.String()+`","account":{"id":"`+adminAccount.String()+`","canAcceptTransfer":`)
	require.Equal(t, 1, reads, "one account statement after the page")
	require.Equal(t, refusedSQL+1, served.Extensions.SQLQueries, "+1 only when such an account is selected and readable")

	// the requests root: its creators are the root's own faces, read before its page by the same step
	listed := f.do(t, f.admin, `query($id:UUID!){requests(resource:$id){edges{node{createdBy{id ... on User{account{id canAcceptTransfer}}}}}}}`,
		map[string]any{"id": child})
	require.Empty(t, listed.Errors, "%+v", listed)
	require.Contains(t, string(listed.Data), `"createdBy":{"id":"`+f.admin.String()+`","account":{"id":"`+adminAccount.String()+`","canAcceptTransfer":`)
}

// Every root that returns an actor face runs the one account step in its read scope: the same host
// account, found only by the page, is served through node, subtree, resolve and a relation; the root's own account
// through actors and viewer.
func TestAccountStepOverRootsOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	hosted := f.space(t, "Hosted root witness", "public")
	var handle string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, hosted).Scan(&handle))
	const host = `host{... on Organization{account{id canAcceptTransfer}}}`
	served := `"account":{"id":"` + f.account.String() + `","canAcceptTransfer":`
	var located struct{ Node struct{ URL string } }
	urlAnswer, _ := f.ask(t, &f.admin, `{node(id:"`+f.org.String()+`"){... on Organization{url}}}`, nil)
	require.NoError(t, json.Unmarshal(urlAnswer.Data, &located))
	require.NotEmpty(t, located.Node.URL)
	direct := `... on Organization{id account{id canAcceptTransfer}}`
	for _, c := range []struct{ root, document string }{
		{"node", `{node(id:"` + hosted.String() + `"){... on Space{` + host + `}}}`},
		{"subtree", `{subtree(root:"` + hosted.String() + `",maxDepth:0,includeRoot:true,first:1){edges{node{... on Space{` + host + `}}}}}`},
		{"resolve", `{resolve(url:"/` + handle + `"){state space{` + host + `}}}`},
		{"relation", `{node(id:"` + f.admin.String() + `"){... on User{memberships{space{` + host + `}}}}}`},
		{"actors", `{actors(filter:{ids:["` + f.org.String() + `"]}){edges{node{... on Organization{account{id canAcceptTransfer}}}}}}`},
		{"viewer", `{viewer{actor{... on User{organizations{organization{account{id canAcceptTransfer}}}}}}}`},
		{"subtree, its row an actor (0d184485d)", `{subtree(root:"` + f.org.String() + `",maxDepth:0,includeRoot:true,first:1){edges{node{` + direct + `}}}}`},
		{"resolve, its node an actor (0d184485d)", `{resolve(url:"` + located.Node.URL + `"){state node{` + direct + `}}}`},
	} {
		answer, _ := f.ask(t, &f.admin, c.document, nil)
		require.Empty(t, answer.Errors, c.root)
		require.Contains(t, string(answer.Data), served, c.root)
	}
	// the page's lookahead: of a first:1 page over two organizations whose accounts the viewer may read, only the
	// returned row's account is read, never the first+1 lookahead's
	f.organization(t, "Lookahead organization")
	pageOf := func(first int) []uuid.UUID {
		answer, _ := f.ask(t, &f.admin, fmt.Sprintf(`{subtree(root:"%s",maxDepth:1,types:["organization"],first:%d){edges{node{... on Organization{id account{id}}}}}}`, entity.PlatformID, first), nil)
		require.Empty(t, answer.Errors)
		var page struct {
			Subtree struct {
				Edges []struct{ Node struct{ ID uuid.UUID } }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &page))
		ids := make([]uuid.UUID, 0, len(page.Subtree.Edges))
		for _, edge := range page.Subtree.Edges {
			ids = append(ids, edge.Node.ID)
		}
		return ids
	}
	two := pageOf(2)
	require.Len(t, two, 2)
	for _, org := range two { // the admin already holds one of them
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`, f.admin, org)
		require.NoError(t, err)
	}
	before := f.trace.accountReads.Load()
	require.Equal(t, two[:1], pageOf(1))
	require.Equal(t, int64(2), f.trace.accountReads.Load()-before, "one account statement (ask runs it twice)")
	require.Equal(t, two[:1], *f.trace.accountOwners.Load(), "the lookahead row reads no account")
}

// V2Foundation's viewer account selection as a signed-in space admin whose account holds ACCOUNT_LICENSE_PLUS: its
// account-ai-assistant-tokens-month entitlement has no declared usage source, so its usage is null, and the viewer is
// served with it (seed sandbox 83e9d723 answered INTERNAL at viewer: the usages array carried the NULL).
func TestViewerAccountEntitlementWithoutUsageOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	var own, plan uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&own))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM license_plan WHERE name='ACCOUNT_LICENSE_PLUS'`).Scan(&plan))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, plan, own)
	require.NoError(t, err)
	answer, _ := f.ask(t, &f.admin, `{viewer{account{id canCreate{kind allowed reason} entitlements{name limit usage}}}}`, nil)
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), `{"name":"account-ai-assistant-tokens-month","limit":10000000,"usage":null}`)
	require.Contains(t, string(answer.Data), `{"name":"account-space-free","limit":3,"usage":`)
}
