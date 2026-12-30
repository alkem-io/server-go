package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestHostedVCAccountTabOverHTTP(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	for id, want := range map[uuid.UUID]string{f.admin: unrelatedPack.String(), f.org: hub.String()} { // the profile path
		answer, _ := f.ask(t, &f.admin, profile, map[string]any{"id": id})
		require.Empty(t, answer.Errors)
		require.Contains(t, string(answer.Data), want)
		require.NotContains(t, string(answer.Data), pack.String(), "a direct_link pack is never listed on a profile")
	}
}

// A pack and a hub read by id through the face batch (deletePreflight's samples) answer their host's selected account as
// every other actor face of the batch does. The organization hosts them and is an ancestor of both, so the sample page
// reaches it as an actor and as a parent: it answers its actor face (with the account it hosts, from the page's catalogue
// carriers) beside its node face, never one of them picked by the plan, so the counts are the same on every run: no
// statement after the page, and none for the account; a caller who may preflight the organization but not read its
// account gets null.
func TestCatalogueHostAccountByIDOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	for kind, detail := range map[string]string{"innovation_pack": `{"listed":true,"discovery_scope":"public"}`,
		"innovation_hub": `{"subdomain":"host-hub","listed":true,"discovery_scope":"public"}`} {
		_, err := f.pool.Exec(t.Context(), `SELECT create_entity_with_profile($1::text::authz_entity_type,$2,replace($1,'_','-'),'Hosted item',
 p_created_by=>$3,p_detail=>$4::jsonb)`, kind, f.account, f.admin, detail)
		require.NoError(t, err)
	}
	support, _ := inviteUser(t, f.pool, "Platform support") // deletes organizations, reads no organization account
	f.hold(t, support, entity.PlatformID, "support")
	read := func(viewer uuid.UUID, host string) (string, int, int64) {
		t.Helper()
		answer, _ := f.ask(t, &viewer, `query($id:UUID!){deletePreflight(id:$id){blockers{samples{node{id
 ... on InnovationPack{host{`+host+`}} ... on InnovationHub{host{`+host+`}}}}}}}`, map[string]any{"id": f.org})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		return string(answer.Data), answer.Extensions.SQL, answer.accountReads
	}
	data, sends, accounts := read(f.operator, "id account{id}")
	require.Equal(t, 2, strings.Count(data, `"host":{"id":"`+f.org.String()+`","account":{"id":"`+f.account.String()+`"}}`), data)
	require.Zero(t, accounts, "the hosts' account travels on the sample page")
	require.Equal(t, 3, sends, "SET, preflight, sample page with the host's actor face and its account")
	data, sends, accounts = read(f.operator, "id")
	require.Equal(t, 2, strings.Count(data, `"host":{"id":"`+f.org.String()+`"}`), data)
	require.Zero(t, accounts)
	require.Equal(t, 3, sends, "SET, preflight, sample page with the host's face: unchanged without host.account")
	data, sends, accounts = read(support, "id account{id}")
	require.Equal(t, 2, strings.Count(data, `"host":{"id":"`+f.org.String()+`","account":null}`), data)
	require.Zero(t, accounts, "a refused account field reads no account")
	require.Equal(t, 3, sends, "SET, preflight, sample page with the host's face")
}

// A late row's pack (a hub's curated agent's account's hosted pack, faced after the page) answers its host's selected
// account as the page's packs do: the late rows and their hosts are faced before the accounts are placed.
// The organization's associate reads the agent's account but not the organization's: null, no error, no statement for it.
func TestLateCatalogueHostAccountOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var hub, pack, aiServer uuid.UUID // the hub on its admin's own account: the pack's host is on no page but the late one
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_hub',a.id,'curating-hub','Curating hub',
 p_created_by=>$1,p_detail=>'{"subdomain":"curating-hub","listed":true,"discovery_scope":"public"}')
 FROM entity a WHERE a.parent_id=$1 AND a.entity_type='account'`, f.admin).Scan(&hub))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,'hosted-pack','Hosted pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&pack))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='ai_server'`).Scan(&aiServer))
	core, err := f.store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	agent, err := app.Creation{Repo: f.store}.CreateVirtualContributor(app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core}),
		f.account, aiServer, core, app.NewContributor{Profile: app.CreationProfile{Name: "Curated agent"}, Engine: "guidance",
			KnowledgeKind: "external", KnowledgeName: "Knowledge", PersonaConfig: json.RawMessage(`{"prompts":[]}`),
			Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1::uuid,id,'{"type":"list"}'::jsonb,$2::uuid FROM attribute_type WHERE namespace='core' AND name='innovation_hub_settings'`, hub, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($1,$2,'item',1)`, hub, agent)
	require.NoError(t, err)
	read := func(viewer uuid.UUID, host string) (string, int, int64) {
		t.Helper()
		answer, _ := f.ask(t, &viewer, `query($id:UUID!){node(id:$id){... on InnovationHub{curated{node{
 ... on Agent{account{id hosted{packs{id host{`+host+`}}}}}}}}}}`, map[string]any{"id": hub})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		return string(answer.Data), answer.Extensions.SQL, answer.accountReads
	}
	packOf := func(host string) string {
		return `"packs":[{"id":"` + pack.String() + `","host":{"id":"` + f.org.String() + `"` + host + `}}]`
	}
	data, sends, accounts := read(f.admin, "id account{id canAcceptTransfer}")
	require.Contains(t, data, packOf(`,"account":{"id":"`+f.account.String()+`","canAcceptTransfer":true}`))
	require.Equal(t, int64(2), accounts, "the agent's and the hub host's accounts, then the late host's")
	require.Equal(t, 8, sends)
	data, sends, accounts = read(f.admin, "id")
	require.Contains(t, data, packOf(""))
	require.Equal(t, int64(1), accounts)
	require.Equal(t, 7, sends, "unchanged without host.account")
	data, sends, accounts = read(f.subject, "id account{id canAcceptTransfer}")
	require.Contains(t, data, packOf(`,"account":null`))
	require.Equal(t, int64(1), accounts, "a refused account field reads no account")
	require.Equal(t, 7, sends)

	// a hub the agent's account hosts curates an agent on the admin's account: that account's host, not its owner, is a
	// late row a round further than the hosted hub (AccountSummary.host counts as a level)
	var second, own uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&own))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_hub',$1,'hosted-hub','Hosted hub',
 p_created_by=>$2,p_detail=>'{"subdomain":"hosted-hub","listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&second))
	other, err := app.Creation{Repo: f.store}.CreateVirtualContributor(app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core}),
		own, aiServer, core, app.NewContributor{Profile: app.CreationProfile{Name: "Second agent"}, Engine: "guidance",
			KnowledgeKind: "external", KnowledgeName: "Knowledge", PersonaConfig: json.RawMessage(`{"prompts":[]}`),
			Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1::uuid,id,'{"type":"list"}'::jsonb,$2::uuid FROM attribute_type WHERE namespace='core' AND name='innovation_hub_settings'`, second, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($1,$2,'item',1)`, second, other)
	require.NoError(t, err)
	answer, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on InnovationHub{curated{node{... on Agent{account{hosted{
 homepages{id curated{node{... on Agent{id account{host{id}}}}}}}}}}}}}}`, map[string]any{"id": hub})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Contains(t, string(answer.Data), `{"id":"`+other.String()+`","account":{"host":{"id":"`+f.admin.String()+`"}}}`)
}

// A hosted row's actor field demands an account whose hosted rows the next round faces, however deep the selection nests:
// a lead's account hosts a space led by an organization whose account hosts another.
func TestHostedChainAccountsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	spaceOn := func(owner uuid.UUID, name string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,$2,$3::jsonb,a.id,$4)
 FROM entity a WHERE a.parent_id=$5 AND a.entity_type='account'`, "p-"+uuid.NewString()[:8], name,
			strings.Replace(inviteSpaceFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"inherit"`, 1), f.admin, owner).Scan(&id))
		return id
	}
	first, second, third := f.organization(t, "First lead"), f.organization(t, "Second lead"), f.organization(t, "Third lead")
	led, last, beyond := spaceOn(first, "Led by the second"), spaceOn(second, "Led by the third"), spaceOn(third, "Beyond the query")
	f.hold(t, first, f.public, "lead")
	f.hold(t, second, led, "lead")
	f.hold(t, third, last, "lead")
	answer, _ := f.ask(t, &f.operator, `query($id:UUID!){node(id:$id){... on Space{leads{id ... on Organization{account{hosted{spaces{id
 leads{id ... on Organization{account{hosted{spaces{id}}}}}}}}}}}}}`, map[string]any{"id": f.public})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Contains(t, string(answer.Data), `"spaces":[{"id":"`+led.String()+`"`)
	require.Contains(t, string(answer.Data), `"spaces":[{"id":"`+last.String()+`"}]`, "the second lead's account, read in the late round, places its hosted space")
	require.NotContains(t, fmt.Sprint(f.trace.page.Load().Args), beyond.String(), "the query's nesting bounds the rounds, never the data")
	t.Logf("statements: %d", answer.Extensions.SQL)
}

// An owner whose account a round reads without details is read again when a later round's field selects them, keeping its
// hosted: a lead's account read for its hosted, then the same organization as its hosted space's host selecting
// canAcceptTransfer, for a viewer who may read that account but not the root space's host's.
func TestLateAccountDetailsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	viewer, _ := inviteUser(t, f.pool, "Lead organization admin")
	lead := f.organization(t, "Leading organization")
	var account, hosted uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, lead).Scan(&account))
	f.hold(t, viewer, lead, "admin")
	f.hold(t, viewer, account, "admin") // TRANSFER_RESOURCE_ACCEPT
	f.hold(t, lead, f.public, "lead")
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Hosted by the lead',$2::jsonb,$3,$4)`,
		"p-"+uuid.NewString()[:8], strings.Replace(inviteSpaceFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"inherit"`, 1),
		account, f.admin).Scan(&hosted))
	answer, _ := f.ask(t, &viewer, `query($id:UUID!){node(id:$id){... on Space{leads{id ... on Organization{account{id hosted{spaces{id
 host{id ... on Organization{account{id canAcceptTransfer}}}}}}}}}}}`, map[string]any{"id": f.public})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Contains(t, string(answer.Data), `"hosted":{"spaces":[{"id":"`+hosted.String()+`"`, "the hosted read first is kept")
	require.Contains(t, string(answer.Data), `"host":{"id":"`+lead.String()+`","account":{"id":"`+account.String()+`","canAcceptTransfer":true}}`,
		"the lead's account read again with its details")
	t.Logf("statements: %d", answer.Extensions.SQL)
}

// Actor.account on a directory root: the host, canAcceptTransfer as the evaluator answers
// it, hosted and externalSubscriptionLinked on every account face, read by the root's one account statement however many
// faces select it (the per-face read is gone).
func TestAccountFacesOverHTTP(t *testing.T) {
	t.Parallel()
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
	require.Equal(t, 4, full.Extensions.SQL, "db/budgets.tsv node 4: SET, relation rows, account rows with their plan assignments, one face page with hosted")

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
	t.Parallel()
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
	t.Parallel()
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
	}{
		{"root", `{node(id:"` + org + `"){... on Organization{account{id canAcceptTransfer}}}}`, f.admin, nil, 3, 1, []string{account}},
		{"root host face (6c07d5cf5)", `query($id:UUID!){node(id:$id){... on Organization{account{host{id about{displayName}}}}}}`,
			f.admin, map[string]any{"id": f.org}, 3, 1, []string{orgHost}},
		{"root host face and plans", `{node(id:"` + org + `"){... on Organization{account{host{id about{displayName}} planAssignments{id}}}}}`,
			f.admin, nil, 3, 1, []string{orgHost, `"planAssignments":[{`}},
		{"aliases", `{node(id:"` + org + `"){... on Organization{a:account{hosted{spaces{id}}} b:account{planAssignments{id}}}}}`,
			f.admin, nil, 3, 1, []string{space, `"planAssignments":[{`}},
		{"relation, account, hosted and plans on one page (096936cdd)",
			`query($id:UUID!){node(id:$id){... on Organization{associateCount account{hosted{spaces{id}} planAssignments{id}}}}}`,
			f.admin, map[string]any{"id": f.org}, 4, 1, []string{`"associateCount":2`, `{"id":"` + space + `"}`, `"planAssignments":[{`}},
		{"relation target", `{node(id:"` + subject + `"){... on User{organizations{organization{account{id canAcceptTransfer}}}}}}`,
			f.admin, nil, 4, 1, []string{account}},
		{"listed organization account (41fb9b185)",
			`query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 4, 1, []string{`"organization":{"id":"` + org + `","account":{"id":"` + account + `","canAcceptTransfer":`}},
		{"relation admins' account", `{actors(filter:{ids:["` + org + `"]}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			f.admin, nil, 4, 1, []string{`"canAcceptTransfer":`}},
		{"admin a relation target (6c07d5cf5)", `query($ids:[UUID!]){actors(filter:{ids:$ids}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			f.subject, map[string]any{"ids": []uuid.UUID{target}}, 4, 1, []string{subjectAdmin}},
		{"admin both a root and a relation target (6c07d5cf5)", `query($ids:[UUID!]){actors(filter:{ids:$ids}){edges{node{id ... on Organization{admins{id account{id canAcceptTransfer}}}}}}}`,
			f.subject, map[string]any{"ids": []uuid.UUID{target, f.subject}}, 4, 1, []string{subjectAdmin}},
		{"root and relation target on one owner", `{actors(filter:{ids:["` + org + `","` + subject + `"]}){edges{node{
 ... on Organization{account{id canAcceptTransfer}} ... on User{organizations{organization{account{planAssignments{id}}}}}}}}}`,
			f.admin, nil, 4, 1, []string{account, `"planAssignments":[{`}},
		{"host account id by the declared reference", `{node(id:"` + space + `"){... on Space{host{id ... on Organization{account{id}}}}}}`,
			f.admin, nil, 2, 0, []string{account}},
		{"host account beyond its id, after the page", `{node(id:"` + space + `"){... on Space{host{id ... on Organization{account{id planAssignments{id}}}}}}}`,
			f.admin, nil, 3, 1, []string{`"account":{"id":"` + account + `","planAssignments":[{`}},
		{"licensed listed host plans (41fb9b185)",
			`query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{planAssignments{externalRef}}}}}}}`,
			f.operator, map[string]any{"id": hosted}, 3, 1, []string{`"planAssignments":[{"externalRef":`}},
		{"hosted of the root account lists every hosted space", `query($id:UUID!){node(id:$id){... on Organization{account{hosted{spaces{id}}}}}}`,
			f.admin, map[string]any{"id": f.org}, 3, 1, []string{`{"id":"` + space + `"}`, `{"id":"` + second.String() + `"}`}},
		{"hosted of a discovered account is complete, past the page",
			`query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{id hosted{spaces{id about{displayName}}}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 4, 1, []string{ // the page's own row and a row absent from it, each with its selected leaf
				`{"id":"` + space + `","about":{"displayName":"Hosted by the organization"}}`,
				`{"id":"` + second.String() + `","about":{"displayName":"Second hosted space"}}`}},
		{"aliases: one discovered account, hosted under one of them",
			`query($id:UUID!){node(id:$id){... on Space{a:host{... on Organization{account{hosted{spaces{id}}}}} b:host{... on Organization{account{id}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 4, 1, []string{`"a":{"account":{"hosted":{"spaces":[`, second.String(), `"b":{"account":{"id":"` + account + `"}}`}},
		{"two aliases of a discovered host's account, one demand", `query($id:UUID!){node(id:$id){... on Space{a:host{... on Organization{account{id}}} b:host{... on Organization{account{planAssignments{id}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{`"a":{"account":{"id":"` + account + `"}}`, `"planAssignments":[{`}},
		{"a discovered account's host face", `query($id:UUID!){node(id:$id){... on Space{host{id ... on Organization{account{host{id about{displayName}}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{orgHost}},
		{"a post's publisher's account", `{node(id:"` + post.String() + `"){... on Post{publishedBy{id ... on User{account{id}}}}}}`,
			f.subject, nil, 3, 1, []string{`"publishedBy":{"id":"` + subject + `","account":{"id":"` + subjectAccount + `"}}`}},
		{"an owner read before the page whose plans only a late field selects",
			`query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}} memberships{space{host{id ... on Organization{account{planAssignments{id}}}}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 5, 1, []string{`"canAcceptTransfer":`, `"planAssignments":[{`}},
		{"an owner read before the page without hosted, hosted selected late",
			`query($id:UUID!){node(id:$id){... on User{organizations{organization{id account{id canAcceptTransfer}}} memberships{space{host{id ... on Organization{account{hosted{spaces{id about{displayName} can{delete}}}}}}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 5, 2, []string{`"canAcceptTransfer":`, // its hosted spaces are its memberships, faced by the page with the leaves hosted selects
				`{"id":"` + second.String() + `","about":{"displayName":"Second hosted space"},"can":{"delete":true}}`}},
		{"resolve: a discovered host's account (541aec74e)", `query($url:String!){resolve(url:$url){state space{host{id ... on Organization{account{id canAcceptTransfer}}}}}}`,
			f.admin, map[string]any{"url": "/" + look(`SELECT handle FROM entity WHERE id=$1`, f.public)}, 3, 1,
			[]string{`"state":"OK"`, `"account":{"id":"` + account + `","canAcceptTransfer":`}},
		{"a discovered account's other fields are served", `query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{id canAcceptTransfer}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{`"account":{"id":"` + account + `","canAcceptTransfer":`}},
		{"subtree connection: a discovered host's account (0c8fefdab)",
			`query($id:UUID!){subtree(root:$id,maxDepth:0,includeRoot:true,first:1){edges{node{... on Space{host{... on Organization{account{id canAcceptTransfer}}}}}}}}`,
			f.admin, map[string]any{"id": hosted}, 3, 1, []string{`"host":{"account":{"id":"` + account + `","canAcceptTransfer":`}},
		{"a relation target's space host account, with the root's own plans (0c8fefdab)",
			`query($id:UUID!){node(id:$id){... on User{account{planAssignments{id}} memberships{space{host{... on Organization{account{id canAcceptTransfer}}}}}}}}`,
			f.admin, map[string]any{"id": f.admin}, 5, 2, []string{`"planAssignments":[`, `"host":{"account":{"id":"` + account + `","canAcceptTransfer":`}},
		{"leads' accounts after the page", `{node(id:"` + f.private.String() + `"){... on Space{leads{id ... on User{account{id canAcceptTransfer}} ... on Organization{account{planAssignments{id}}}}}}}`,
			f.admin, nil, 3, 1, []string{`"account":{"id":"` + subjectAccount + `","canAcceptTransfer":`, `"planAssignments":[{`}},
		{"author's account after the page", `{node(id:"` + post.String() + `"){... on Post{author{id ... on User{account{id canAcceptTransfer}}}}}}`,
			f.subject, nil, 3, 1, []string{`"author":{"id":"` + subject + `","account":{"id":"` + subjectAccount + `"`}},
		{"author's account refused", `{node(id:"` + post.String() + `"){... on Post{author{id ... on User{account{id canAcceptTransfer}}}}}}`,
			f.hidden, nil, 2, 0, []string{`"author":{"id":"` + subject + `","account":null}`}},
		{"host account under the face's account-field verdict", `{node(id:"` + space + `"){... on Space{host{id ... on Organization{account{id planAssignments{id}}}}}}}`,
			f.hidden, nil, 2, 0, []string{`"account":null`}},
		{"Viewer.account, its id alone (0d5b018cd)", `{viewer{account{id}}}`, f.admin, nil, 2, 1, []string{`"account":{"id":"` + adminAccount + `"}`}},
		{"Viewer.account host (41fb9b185)", `{viewer{account{host{id}}}}`, f.admin, nil, 3, 1, []string{`"host":{"id":"` + f.admin.String() + `"}`}},
		{"Viewer.account id and host", `{viewer{account{id host{id}}}}`, f.admin, nil, 3, 1, []string{adminAccount, f.admin.String()}},
		{"Viewer.actor account (41fb9b185)", `{viewer{actor{... on User{account{id canAcceptTransfer}}}}}`, f.admin, nil, 3, 1,
			[]string{`"account":{"id":"` + adminAccount + `","canAcceptTransfer":`}},
		{"Viewer.actor plans with Viewer.account (096936cdd)", `{viewer{actor{... on User{account{planAssignments{id}}}} account{id}}}`,
			f.admin, nil, 3, 1, []string{`"planAssignments":[`, `"account":{"id":"` + adminAccount + `"}`}},
		{"Viewer.actor then Viewer.account with host face", `{viewer{actor{... on User{account{planAssignments{id}}}} account{id host{id about{displayName}}}}}`,
			f.admin, nil, 3, 1, []string{`"planAssignments":[`, adminHost}},
		{"Viewer.account then Viewer.actor", `{viewer{account{id hosted{spaces{id}}} actor{... on User{account{planAssignments{id}}}}}}`,
			f.admin, nil, 3, 1, []string{`"planAssignments":[`, `"hosted":{`}},
		{"Viewer.account across a fragment (0d5b018cd)",
			`{viewer{account{id canAcceptTransfer} ...Host}} fragment Host on Viewer { account { host { id about{displayName} } } }`,
			f.admin, nil, 3, 1, []string{`"id":"` + adminAccount + `","canAcceptTransfer":`, adminHost}},
	} {
		answer, _ := f.ask(t, &c.viewer, c.document, c.vars)
		require.Empty(t, answer.Errors, c.name)
		for _, value := range c.served {
			require.Contains(t, string(answer.Data), value, c.name)
		}
		require.Equal(t, c.sql, answer.Extensions.SQL, "%s: statements", c.name)
		require.Equal(t, int64(c.accounts), answer.accountReads, "%s: account statements", c.name)
	}

	// late hosted items answer every selected leaf as on the page, the catalogue leaves included, through the root's own face
	// loader, the catalogue fields riding the face rows; each composition's exact sends. node(User) 8 with credential
	// methods and subtree 5 still cross their ceilings (7, 4): a known excess, never a new ceiling
	var pack, hub uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_pack',$1,'late-pack','Late pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&pack))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_hub',$1,'latehub','Late hub',
 p_created_by=>$2,p_detail=>'{"subdomain":"latehub","listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&hub))
	packLeaves := `{"id":"` + pack.String() + `","listed":true,"templateCount":0}`
	hubLeaves := `{"id":"` + hub.String() + `","subdomain":"latehub"}`
	catalogue := `packs{id listed templateCount} homepages{id subdomain}`
	host := `host{... on Organization{account{planAssignments{id} hosted{spaces{id} ` + catalogue + `}}}}`
	for _, c := range []struct {
		name, document string
		vars           map[string]any
		sql            int
	}{
		{"node: SET, page, late account, late faces with their catalogue fields",
			`query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{hosted{` + catalogue + `}}}}}}}`, map[string]any{"id": hosted}, 4},
		{"subtree: SET, page, late account with its plans, late faces with their catalogue fields",
			`query($id:UUID!){subtree(root:$id,maxDepth:0,includeRoot:true,first:1){edges{node{... on Space{` + host + `}}}}}`, map[string]any{"id": hosted}, 4},
		{"node: SET, relations, account, page, late account with its plans, late faces with their catalogue fields",
			`query($id:UUID!){node(id:$id){... on User{account{planAssignments{id}} memberships{space{` + host + `}}}}}`, map[string]any{"id": f.admin}, 6},
		{"node: the same with the user's credential methods (the true node maximum)",
			`query($id:UUID!){node(id:$id){... on User{credentialTypes oidcProviders account{planAssignments{id}} memberships{space{` + host + `}}}}}`,
			map[string]any{"id": f.admin}, 7},
		{"viewer: SET, relations, account, page, late account with its plans, late faces with their catalogue fields",
			`{viewer{account{planAssignments{id}} actor{... on User{memberships{space{` + host + `}}}}}}`, nil, 6},
	} {
		answer, _ := f.ask(t, &f.admin, c.document, c.vars)
		require.Empty(t, answer.Errors, c.name)
		require.Contains(t, string(answer.Data), `"id":"`+pack.String()+`"`, c.name)
		require.Contains(t, string(answer.Data), `"id":"`+hub.String()+`"`, c.name)
		require.Contains(t, string(answer.Data), packLeaves, c.name)
		require.Contains(t, string(answer.Data), hubLeaves, c.name)
		require.Equal(t, c.sql, answer.Extensions.SQL, c.name)
	}

	// a mixed late batch: the host's hosted is read for the host alone; the lead selecting only its account details reads
	// its account (served, not denied) without hosted, so its own hosted space is never faced
	var leadSpace uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Lead hosted',$2::jsonb,$3,$4)`,
		"p-"+uuid.NewString()[:8], inviteSpaceFacts, uuid.MustParse(subjectAccount), f.subject).Scan(&leadSpace))
	mixedLate, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Space{host{... on Organization{account{hosted{spaces{id}}}}}
 leads{id ... on User{account{id canAcceptTransfer}}}}}}`, map[string]any{"id": f.private})
	require.Empty(t, mixedLate.Errors)
	require.Contains(t, string(mixedLate.Data), `{"id":"`+second.String()+`"}`)
	require.Contains(t, string(mixedLate.Data), `"account":{"id":"`+subjectAccount+`","canAcceptTransfer":`)
	require.Equal(t, []uuid.UUID{f.org}, *f.trace.accountHosted.Load(), "hosted is read for the owner that selects it")
	require.NotContains(t, fmt.Sprint(f.trace.page.Load().Args), leadSpace.String(), "no face read of an unselected hosted row")
	require.Equal(t, 4, mixedLate.Extensions.SQL, "SET, page, the late account statement, the late face read")

	// an authorized empty hosted list, apart from the denial: an organization leading the space hosts nothing
	f.hold(t, target, f.public, "lead")
	leads := `query($id:UUID!){node(id:$id){... on Space{leads{id ... on Organization{account{hosted{spaces{id} packs{id}}}}}}}}`
	empty, _ := f.ask(t, &f.subject, leads, map[string]any{"id": f.public})
	require.Empty(t, empty.Errors)
	require.Contains(t, string(empty.Data), `{"id":"`+target.String()+`","account":{"hosted":{"spaces":[],"packs":[]}}}`)
	denied, _ := f.ask(t, &f.outsider, leads, map[string]any{"id": f.public})
	require.Empty(t, denied.Errors)
	require.Contains(t, string(denied.Data), `{"id":"`+target.String()+`","account":null}`)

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
	refused, _ := f.ask(t, &f.hidden, `{node(id:"`+post.String()+`"){... on Post{author{id ... on User{account{id canAcceptTransfer}}}}}}`, nil)
	require.Empty(t, refused.Errors)
	require.Contains(t, string(refused.Data), `"author":{"id":"`+subject+`","account":{"id":"`+subjectAccount+`","canAcceptTransfer":false}}`)
	require.Equal(t, 3, refused.Extensions.SQL)
	require.Equal(t, int64(1), refused.accountReads, "one account statement")
}

// The account demand stays with the relation field that selected it: of an
// organization's admin and owner, only the admin's account is read when only admins selects account.
func TestAccountOwnersByRelationOverHTTP(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	pageOf := func(first int) ([]uuid.UUID, int64) {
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
		return ids, answer.accountReads
	}
	two, _ := pageOf(2)
	require.Len(t, two, 2)
	for _, org := range two { // the admin already holds one of them
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`, f.admin, org)
		require.NoError(t, err)
	}
	one, accounts := pageOf(1)
	require.Equal(t, two[:1], one)
	require.Equal(t, int64(1), accounts, "one account statement")
	require.Equal(t, two[:1], *f.trace.accountOwners.Load(), "the lookahead row reads no account")
}

// V2Foundation's viewer account selection as a signed-in space admin whose account holds ACCOUNT_LICENSE_PLUS: its
// account-ai-assistant-tokens-month entitlement has no declared usage source, so its usage is null, and the viewer is
// served with it (the usages array carrying that NULL once answered INTERNAL at viewer).
func TestViewerAccountEntitlementWithoutUsageOverHTTP(t *testing.T) {
	t.Parallel()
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

// A pack's templateCount reads its templates and asks their READ only after the page tier admits the field: an
// admitted pack's three templates are one keyed workset counted in one evaluator call; a pack whose templateCount is masked
// reads no template row and asks nothing, its face otherwise served, in the same one statement.
func TestCatalogueTemplateCountAfterTheTierOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var pack uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,'tier-pack','Tier pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&pack))
	for range 3 {
		_, err := f.pool.Exec(ctx, `WITH e AS (SELECT create_entity_with_profile('template',$1,$2,'Pack template',NULL,NULL,$3) AS id)
 INSERT INTO template(id,kind) SELECT id,'post' FROM e`, pack, "tpl-"+uuid.NewString()[:8], f.admin)
		require.NoError(t, err)
	}
	const document = `query($id:UUID!){node(id:$id){... on InnovationPack{about{displayName} templateCount}}}`
	workset := regexp.MustCompile(`CTE catalogue_template\n\s+->[^\n]*(rows=\d+|never executed)`)
	read := func() (string, string, int) {
		t.Helper()
		answer, _ := f.ask(t, &f.outsider, document, map[string]any{"id": pack})
		require.Empty(t, answer.Errors)
		sent := f.trace.page.Load()
		tx, err := f.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, f.outsider.String())
		require.NoError(t, err)
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+sent.SQL, sent.Args...)
		require.NoError(t, err)
		var plan strings.Builder
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			plan.WriteString(line + "\n")
		}
		require.NoError(t, rows.Err())
		require.Len(t, workset.FindStringSubmatch(plan.String()), 2, plan.String())
		return string(answer.Data), plan.String(), answer.Extensions.SQL
	}
	data, plan, sends := read()
	require.JSONEq(t, `{"node":{"about":{"displayName":"Tier pack"},"templateCount":3}}`, data)
	require.Equal(t, "rows=3", workset.FindStringSubmatch(plan)[1], "the admitted pack's templates, read once")
	require.Equal(t, 2, sends, "SET and the one page statement")
	_, err := f.pool.Exec(ctx, `UPDATE entity_type_config SET read_field_privileges=read_field_privileges||
 ARRAY[ROW('templateCount','PLATFORM_PROMOTE_MANAGE')::authz_read_field_privilege] WHERE entity_type='innovation_pack'`)
	require.NoError(t, err)
	data, plan, sends = read()
	require.JSONEq(t, `{"node":{"about":{"displayName":"Tier pack"},"templateCount":null}}`, data, "the masked field answers null")
	require.Contains(t, []string{"rows=0", "never executed"}, workset.FindStringSubmatch(plan)[1], "a masked pack reads no template row")
	require.Regexp(t, `Function Scan on authz_evaluate r[^\n]*never executed`, plan, "and asks no template READ")
	require.Equal(t, 2, sends)
}

// A catalogue carrier runs only over its selected keys: a page selecting no catalogue field executes no pack,
// hub, account-host, template or count scan, in the custom and the generic plan alike; a page selecting them runs each
// selected scan once, and the host's account read stays idle while host is not selected.
func TestCatalogueCarriersRunOnlyForSelectedKeysOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	f.space(t, "Hosted catalogue", "public")
	var pack uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,'keyed-pack','Keyed pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&pack))
	_, err := f.pool.Exec(ctx, `WITH e AS (SELECT create_entity_with_profile('template',$1,'keyed-template','Pack template',NULL,NULL,$2) AS id)
 INSERT INTO template(id,kind) SELECT id,'post' FROM e`, pack, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `SELECT create_entity_with_profile('innovation_hub',$1,'keyedhub','Keyed hub',
 p_created_by=>$2,p_detail=>'{"subdomain":"keyedhub","listed":true,"discovery_scope":"public"}')`, f.account, f.admin)
	require.NoError(t, err)
	page := func(catalogue string) string {
		return `query($id:UUID!){node(id:$id){... on User{memberships{space{host{... on Organization{account{hosted{` + catalogue + `}}}}}}}}}`
	}
	for _, generic := range []bool{false, true} {
		answer, _ := f.ask(t, &f.admin, page(`packs{id about{displayName}} homepages{id about{displayName}}`), map[string]any{"id": f.admin})
		require.Empty(t, answer.Errors)
		require.Contains(t, string(answer.Data), pack.String())
		idle := catalogueScans(t, f, generic)
		require.GreaterOrEqual(t, len(idle), 4, "the pack, hub, template and account scans are in the plan: %v", idle)
		for _, scan := range idle {
			require.Contains(t, scan, "never executed", "generic=%v: no catalogue field selected, no catalogue read", generic)
		}
		answer, _ = f.ask(t, &f.admin, page(`packs{id listed templateCount} homepages{id subdomain}`), map[string]any{"id": f.admin})
		require.Empty(t, answer.Errors)
		require.Contains(t, string(answer.Data), `"templateCount":1`)
		require.Contains(t, string(answer.Data), `"subdomain":"keyedhub"`)
		for _, scan := range catalogueScans(t, f, generic) {
			if strings.Contains(scan, "on entity a") { // host is not selected: its account carrier stays idle
				require.Contains(t, scan, "never executed", "generic=%v: an unselected field reads nothing", generic)
				continue
			}
			require.Regexp(t, `loops=1\)`, scan, "generic=%v: each selected catalogue read runs once", generic)
		}
	}
}

// catalogueScans EXPLAINs (ANALYZE) the last page statement in its custom or forced generic plan and returns the
// catalogue scans: the pack, hub, template, account-host and count reads.
func catalogueScans(t *testing.T, f *profileFixture, generic bool) []string {
	t.Helper()
	ctx := t.Context()
	sent := f.trace.page.Load()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, f.admin.String())
	require.NoError(t, err)
	statement, args := "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+sent.SQL, sent.Args
	if generic {
		_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode=force_generic_plan; PREPARE catalogue_page AS "+sent.SQL)
		require.NoError(t, err)
		// EXPLAIN EXECUTE takes no bound parameter: the arguments go in as literals of their prepared types
		var types, literals []string
		require.NoError(t, tx.QueryRow(ctx, `SELECT parameter_types::text[] FROM pg_prepared_statements WHERE name='catalogue_page'`).Scan(&types))
		quoted := make([]string, len(types))
		for i, kind := range types {
			quoted[i] = fmt.Sprintf("quote_nullable($%d::%s)||'::%s'", i+1, kind, kind)
		}
		require.NoError(t, tx.QueryRow(ctx, "SELECT ARRAY["+strings.Join(quoted, ",")+"]", sent.Args...).Scan(&literals))
		statement, args = "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) EXECUTE catalogue_page("+strings.Join(literals, ",")+")", nil
	}
	rows, err := tx.Query(ctx, statement, args...)
	require.NoError(t, err)
	var lines []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	require.NoError(t, rows.Err())
	if generic { // a prepared statement outlives the transaction on its pooled session
		_, err = tx.Exec(ctx, "DEALLOCATE catalogue_page")
		require.NoError(t, err)
	}
	return catalogueScanNodes(lines)
}

// A pack on the viewer's own account answers its host's account in `viewer.account.hosted`: the agents' actor fields add to the
// packs' and homepages' hosts instead of replacing them (viewer.go hostedSelection).
func TestViewerHostedPackHostAccountOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var pack, account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&account))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',$1,'own-pack','Own pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, account, f.admin).Scan(&pack))
	answer, _ := f.ask(t, &f.admin, `{viewer{account{id hosted{packs{id host{id account{id}}}}}}}`, nil)
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Contains(t, string(answer.Data), `"id":"`+pack.String()+`","host":{"id":"`+f.admin.String()+`","account":{"id":"`+account.String()+`"}}`)
}

// catalogueScanNodes picks the catalogue scan nodes, each judged with its detail lines.
func catalogueScanNodes(lines []string) []string {
	// a scan node with its detail lines; the catalogue ones are the pack, hub, template, account-host and count reads
	catalogue := regexp.MustCompile(`on innovation_(pack|hub)|on catalogue_template`)
	keyed := regexp.MustCompile(`= ANY \(+\(?InitPlan`)
	var found []string
	for i, line := range lines {
		if !strings.Contains(line, "Scan on ") && !strings.Contains(line, "Scan using ") {
			continue
		}
		node := line
		for j := i + 1; j < len(lines) && !strings.Contains(lines[j], "->"); j++ {
			node += "\n" + lines[j]
		}
		if catalogue.MatchString(node) || strings.Contains(node, "on entity ") && keyed.MatchString(node) &&
			(strings.Contains(node, "'template'::") || strings.Contains(node, "'account'::")) {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}
