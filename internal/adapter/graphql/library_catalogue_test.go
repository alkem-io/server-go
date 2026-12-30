package graphql_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const catalogueList = `query($type: LibraryItemType!, $scope: UUID, $first: Int, $after: String) {
 library(filter: { itemType: $type, scope: $scope }, first: $first, after: $after) {
  totalCount edges { node { id entityType
   ... on InnovationPack { listed searchVisibility about { displayName } can { delete } }
   ... on InnovationHub { url tags listed searchVisibility subdomain about { displayName } host { id } can { update delete } } } }
  pageInfo { hasNextPage endCursor } } }`

type catalogueCard struct {
	ID               uuid.UUID
	EntityType       string
	URL              *string
	Tags             []string
	Listed           *bool
	SearchVisibility *string
	Subdomain        *string
	About            struct{ DisplayName *string }
	Host             *struct{ ID uuid.UUID }
	Can              *struct{ Update, Delete bool }
}

// The platform as the library scope is the admin list of a catalogue
// type, every pack or hub newest first (legacy platform.admin.resolver.fields.ts:105-150), admitted by the type's
// declared admin list privilege, which content-full-access and support hold by implication; every other caller is refused
// with no rows and no count. Without a scope the hubs' public library lists the listed hubs whose discovery scope is public,
// for any caller (legacy library.service.ts:73-80), and node(id) answers the same hub face.
func TestCatalogueAdminListsAndHubsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), statement, args...)
		require.NoError(t, err)
	}
	day := func(year int) time.Time { return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC) }
	platformUser := func(role string) app.ActorContext {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (g->>'user_id')::uuid FROM create_user_graph(NULL,$1,'Catalogue','Admin','Catalogue admin') g`,
			uuid.NewString()+"@example.test").Scan(&id))
		exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),$2)`, id, role)
		return app.ActorContext{Requester: id, Effective: id}
	}
	admin, support := platformUser("content-full-access"), platformUser("support")
	item := func(kind, name, scope string, listed bool, created time.Time) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile($1,$2,$3,$4,NULL,NULL,$5)`,
			kind, f.account, "cat-"+uuid.NewString(), name, f.owner.Requester).Scan(&id))
		if kind == "innovation_hub" {
			exec(`INSERT INTO innovation_hub(id,subdomain,listed,discovery_scope) VALUES($1,$2,$3,$4)`, id, "hub-"+id.String()[24:], listed, scope)
		} else {
			exec(`INSERT INTO innovation_pack(id,listed,discovery_scope) VALUES($1,$2,$3)`, id, listed, scope)
		}
		dateAndTag(t, f, id, created, "Catalogue")
		return id
	}
	hidden := item("innovation_pack", "Hidden pack", "direct_link", false, day(2030))
	exec(`UPDATE entity SET created_at=$2 WHERE id=$1`, f.listed, day(2020))
	exec(`UPDATE entity SET created_at=$2 WHERE id=$1`, f.unlisted, day(2021))
	publicHub := item("innovation_hub", "Public hub", "public", true, day(2022))
	organizationHub := item("innovation_hub", "Organization hub", "own_organization", true, day(2023))
	unlistedHub := item("innovation_hub", "Unlisted hub", "public", false, day(2024))

	exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1::uuid,id,'{"type":"list"}'::jsonb,$3::uuid FROM attribute_type WHERE namespace='core' AND name='innovation_hub_settings'
 UNION ALL SELECT $2::uuid,id,'{"type":"visibility","status_filter":["active","demo"]}'::jsonb,$3::uuid FROM attribute_type
 WHERE namespace='core' AND name='innovation_hub_settings'`, publicHub, organizationHub, f.owner.Requester)
	exec(`INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
 VALUES($1,$2,'item',5),($1,$3,'item',1)`, publicHub, f.listed, hidden)
	const hubRead = `query($id:UUID!){node(id:$id){... on InnovationHub {
 selection{mode statusFilter} curated{role sortOrder node{id ... on InnovationPack{about{displayName}}}}
 }}}`
	own := f.request(t, f.owner, hubRead, map[string]any{"id": publicHub})
	require.Empty(t, own.Errors)
	require.JSONEq(t, `{"selection":{"mode":"LIST","statusFilter":null},"curated":[{"role":"item","sortOrder":1,"node":{"id":"`+
		hidden.String()+`","about":{"displayName":"Hidden pack"}}},{"role":"item","sortOrder":5,"node":{"id":"`+f.listed.String()+
		`","about":{"displayName":"Listed pack"}}}]}`, string(own.Data["node"]))
	visibility := f.request(t, f.owner, hubRead, map[string]any{"id": organizationHub})
	require.Empty(t, visibility.Errors)
	require.JSONEq(t, `{"selection":{"mode":"VISIBILITY","statusFilter":["ACTIVE","DEMO"]},"curated":[]}`, string(visibility.Data["node"]))
	host := "https://hub-" + publicHub.String()[24:] + "/home"
	home := f.request(t, f.owner, `query($url:String!){resolve(url:$url){state homepage{id subdomain selection{mode} curated{node{id}}}}}`,
		map[string]any{"url": host})
	require.Empty(t, home.Errors)
	require.Contains(t, string(home.Data["resolve"]), publicHub.String())
	require.Contains(t, string(home.Data["resolve"]), `"mode":"LIST"`)

	// An archived space has no face for this editor; present it between two visible entries.
	exec(`UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar WHERE entity_id=$1 AND fact_id='visibility'`,
		f.privateRoot)
	exec(`INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($1,$2,'item',3)`, publicHub, f.privateRoot)
	masked := f.request(t, f.owner, hubRead, map[string]any{"id": publicHub})
	require.Empty(t, masked.Errors)
	require.NotContains(t, string(masked.Data["node"]), f.privateRoot.String())
	const setCurated = `mutation($hub:UUID!, $items:[UUID!]!){setReferences(owner:$hub,role:"item",targets:$items){
 ... on InnovationHub { curated{sortOrder node{id entityType}} }
 }}`
	edit := f.request(t, f.owner, setCurated, map[string]any{"hub": publicHub, "items": []uuid.UUID{f.listed, hidden, f.root}})
	require.Empty(t, edit.Errors)
	require.NotContains(t, string(edit.Data["setReferences"]), f.privateRoot.String())
	var saved []uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(target_entity_id ORDER BY sort_order)
 FROM entity_reference WHERE owner_entity_id=$1 AND role='item'`, publicHub).Scan(&saved))
	require.Equal(t, []uuid.UUID{f.listed, f.privateRoot, hidden, f.root}, saved)
	denied := f.request(t, f.owner, setCurated, map[string]any{"hub": publicHub, "items": []uuid.UUID{f.privateRoot}})
	require.Len(t, denied.Errors, 1)
	require.Equal(t, "NOT_FOUND", denied.Errors[0].Extensions.Code)

	read := func(actor app.ActorContext, kind string, scope *uuid.UUID, first int, after *string) (int, []catalogueCard, *string, []string) {
		t.Helper()
		answer := f.request(t, actor, catalogueList, map[string]any{"type": kind, "scope": scope, "first": first, "after": after})
		codes := make([]string, 0, len(answer.Errors))
		for _, failure := range answer.Errors {
			codes = append(codes, failure.Extensions.Code)
		}
		if len(codes) > 0 {
			require.Empty(t, answer.Data) // no rows and no count
			return 0, nil, nil, codes
		}
		require.LessOrEqual(t, answer.Extensions.SQLQueries, testkit.Budget(t, catalogueList).MaxSQL)
		var page struct {
			TotalCount int
			Edges      []struct{ Node catalogueCard }
			PageInfo   struct {
				HasNextPage bool
				EndCursor   *string
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data["library"], &page))
		cards := make([]catalogueCard, len(page.Edges))
		for i, edge := range page.Edges {
			cards[i] = edge.Node
		}
		if !page.PageInfo.HasNextPage {
			page.PageInfo.EndCursor = nil
		}
		return page.TotalCount, cards, page.PageInfo.EndCursor, nil
	}
	walk := func(actor app.ActorContext, kind string, scope *uuid.UUID) (int, []uuid.UUID) {
		t.Helper()
		var ids []uuid.UUID
		total, after := 0, (*string)(nil)
		for {
			var cards []catalogueCard
			var codes []string
			total, cards, after, codes = read(actor, kind, scope, 1, after)
			require.Empty(t, codes)
			for _, card := range cards {
				ids = append(ids, card.ID)
			}
			if after == nil {
				return total, ids
			}
		}
	}
	platform := entity.PlatformID
	for name, holder := range map[string]app.ActorContext{"content-full-access": admin, "support": support} {
		total, ids := walk(holder, "INNOVATION_PACK", &platform)
		require.Equal(t, 3, total, name)
		require.Equal(t, []uuid.UUID{hidden, f.unlisted, f.listed}, ids, name)
		total, ids = walk(holder, "INNOVATION_HUB", &platform)
		require.Equal(t, 3, total, name)
		require.Equal(t, []uuid.UUID{unlistedHub, organizationHub, publicHub}, ids, name)
	}
	_, packs, _, _ := read(admin, "INNOVATION_PACK", &platform, 20, nil)
	_, supportPacks, _, _ := read(support, "INNOVATION_PACK", &platform, 20, nil)
	// DELETE: content-full-access by implication (6a), not support's list privilege
	require.True(t, packs[0].Can.Delete)
	require.False(t, supportPacks[0].Can.Delete)
	require.Equal(t, "Hidden pack", *packs[0].About.DisplayName)
	require.False(t, *packs[0].Listed)
	require.Equal(t, "HIDDEN", *packs[0].SearchVisibility)
	require.True(t, *packs[2].Listed)
	require.Equal(t, "PUBLIC", *packs[2].SearchVisibility)
	_, hubs, _, _ := read(admin, "INNOVATION_HUB", &platform, 20, nil)
	require.Equal(t, "ACCOUNT", *hubs[1].SearchVisibility)
	require.False(t, *hubs[0].Listed)

	for name, refused := range map[string]app.ActorContext{"anonymous": {Anonymous: true}, "stranger": f.stranger, "owner": f.owner} {
		for _, kind := range []string{"INNOVATION_PACK", "INNOVATION_HUB"} {
			_, _, _, codes := read(refused, kind, &platform, 20, nil)
			require.Equal(t, []string{"FORBIDDEN"}, codes, name+" "+kind)
		}
		_, _, _, codes := read(refused, "INNOVATION_HUB", &f.account, 20, nil)
		require.Equal(t, []string{"UNAVAILABLE"}, codes, name)
	}
	total, ids := walk(f.stranger, "INNOVATION_PACK", &f.account)
	require.Equal(t, 2, total)
	require.Equal(t, []uuid.UUID{f.unlisted, f.listed}, ids)

	node := func(actor app.ActorContext, id uuid.UUID) catalogueCard {
		t.Helper()
		answer := f.request(t, actor, `query($id: UUID!) { node(id: $id) { id entityType ... on InnovationHub {
		 url tags listed searchVisibility subdomain about { displayName } host { id } can { update delete } } } }`, map[string]any{"id": id})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var card catalogueCard
		require.NoError(t, json.Unmarshal(answer.Data["node"], &card))
		return card
	}
	var handle string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, publicHub).Scan(&handle))
	for name, viewer := range map[string]app.ActorContext{"anonymous": {Anonymous: true}, "stranger": f.stranger, "owner": f.owner} {
		total, ids := walk(viewer, "INNOVATION_HUB", nil)
		require.Equal(t, 1, total, name)
		require.Equal(t, []uuid.UUID{publicHub}, ids, name)
		_, cards, _, _ := read(viewer, "INNOVATION_HUB", nil, 20, nil)
		hub := cards[0]
		require.Equal(t, "innovation_hub", hub.EntityType, name)
		require.Equal(t, "/hub/"+handle, *hub.URL, name)
		require.Equal(t, "Public hub", *hub.About.DisplayName, name)
		require.Equal(t, []string{"Catalogue"}, hub.Tags, name)
		require.Equal(t, "hub-"+publicHub.String()[24:], *hub.Subdomain, name)
		require.True(t, *hub.Listed, name)
		require.Equal(t, "PUBLIC", *hub.SearchVisibility, name)
		require.Equal(t, f.owner.Requester, hub.Host.ID, name)
		require.Equal(t, name == "owner", hub.Can.Update, name)
		require.Equal(t, name == "owner", hub.Can.Delete, name)
		require.Equal(t, hub, node(viewer, publicHub), name)
	}

	// the same stored discovery pair on a virtual contributor, served to its host at READ (Agent.listed, searchVisibility)
	var vc uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('virtual_contributor',$1,$2,'Catalogue VC',p_created_by=>$3) AS id)
	 INSERT INTO agent(id,kind,status,entity_type,listed,discovery_scope) SELECT id,'vc','ready','virtual_contributor',true,'own_organization' FROM e RETURNING id`,
		f.account, "cat-"+uuid.NewString()[:12], f.owner.Requester).Scan(&vc))
	answer := f.request(t, f.owner, `query($id: UUID!) { node(id: $id) { ... on Agent { listed searchVisibility } } }`, map[string]any{"id": vc})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.JSONEq(t, `{"listed":true,"searchVisibility":"ACCOUNT"}`, string(answer.Data["node"]))
	// Prove the existing curation write and mixed-card read share the same target faces.
	mixed := f.request(t, f.owner, setCurated, map[string]any{"hub": publicHub, "items": []uuid.UUID{f.root, vc, f.listed}})
	require.Empty(t, mixed.Errors)
	const curatedCards = `curated{node{id entityType ... on Space{depth url about{displayName} host{id}}
  ... on Agent{url about{displayName} account{host{id}}}
  ... on InnovationPack{url host{id}}}}`
	cards := f.request(t, f.owner, `query($id:UUID!){node(id:$id){... on InnovationHub {`+curatedCards+`}}}`,
		map[string]any{"id": publicHub})
	require.Empty(t, cards.Errors)
	require.LessOrEqual(t, cards.Extensions.SQLQueries, 7, "the populated hub fits the node statement budget")
	for _, id := range []uuid.UUID{f.root, vc, f.listed} {
		require.Contains(t, string(cards.Data["node"]), id.String())
	}
	require.Contains(t, string(cards.Data["node"]), `"depth":0`)
	require.Contains(t, string(cards.Data["node"]), `"displayName":"Catalogue VC"`)
	beforePages := f.trace.queries.Load()
	composed := f.request(t, f.owner, `query($url:String!){resolve(url:$url){state homepage{
 id subdomain host{id about{displayName}} selection{mode statusFilter} `+curatedCards+`}}}`, map[string]any{"url": host})
	require.Empty(t, composed.Errors)
	pageSends := f.trace.queries.Load() - beforePages
	require.LessOrEqual(t, pageSends, int64(2), "the homepage and its selected cards share a page")
	require.LessOrEqual(t, composed.Extensions.SQLQueries, 7, "the composed homepage statement budget")
	for _, id := range []uuid.UUID{publicHub, f.root, vc, f.listed} {
		require.Contains(t, string(composed.Data["resolve"]), id.String())
	}
	require.Contains(t, string(composed.Data["resolve"]), `"account":{"host":{"id":"`+f.owner.Requester.String()+`"}}`)
	t.Logf("composed Hub homepage: %d SQL sends, %d shared page sends", composed.Extensions.SQLQueries, pageSends)

	invalid := f.request(t, f.owner, setCurated, map[string]any{"hub": publicHub, "items": []uuid.UUID{f.tile}})
	require.Len(t, invalid.Errors, 1)
	require.Equal(t, "VALIDATION", invalid.Errors[0].Extensions.Code, "subspaces cannot be added to a hub")
}

const hubCursors = `query($scope: UUID, $terms: [String!], $first: Int, $after: String) {
 library(filter: { itemType: INNOVATION_HUB, scope: $scope, terms: $terms }, first: $first, after: $after) {
  totalCount edges { cursor node { id } } pageInfo { hasNextPage endCursor } } }`

// The hubs' public library and the platform admin's hub catalogue follow the shared paging rule (#237): hubs the viewer
// may not see between the visible ones and at the end never anchor a page or make a next page. The public library hides
// the unlisted and the non-public hubs (a hub declares no promote fact, so there is no promoted group); the admin
// catalogue lists every hub newest first, and its term leaves the others out.
func TestLibraryHubsServeTheirLastRowsCursorOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), statement, args...)
		require.NoError(t, err)
	}
	hub := func(name, scope string, listed bool, year int) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_hub',$1,$2,$3,NULL,NULL,$4)`,
			f.account, "cursor-hub-"+uuid.NewString(), name, f.owner.Requester).Scan(&id))
		exec(`INSERT INTO innovation_hub(id,subdomain,listed,discovery_scope) VALUES($1,$2,$3,$4)`, id, "hub-"+id.String()[24:], listed, scope)
		dateAndTag(t, f, id, time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC))
		return id
	}
	// newest first: shown hubs with hidden ones between them, then a tail of hidden ones only
	newest := hub("Shown hub 2030", "public", true, 2030)
	hub("Other hub 2029", "public", false, 2029)
	second := hub("Shown hub 2028", "public", true, 2028)
	hub("Other hub 2027", "own_organization", true, 2027)
	hub("Other hub 2026", "direct_link", false, 2026)
	third := hub("Shown hub 2025", "public", true, 2025)
	fourth := hub("Shown hub 2024", "public", true, 2024)
	hub("Other hub 2023", "public", false, 2023)
	oldest := hub("Shown hub 2022", "public", true, 2022)
	hub("Other hub 2021", "own_organization", false, 2021)
	hub("Other hub 2020", "direct_link", true, 2020)
	hub("Other hub 2019", "public", false, 2019)
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (g->>'user_id')::uuid FROM create_user_graph(NULL,$1,'Cursor','Admin','Cursor admin') g`,
		uuid.NewString()+"@example.test").Scan(&id))
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access')`, id)
	admin := app.ActorContext{Requester: id, Effective: id}
	ask := func(actor app.ActorContext, scope *uuid.UUID, terms []string, expected int) func(int, *string) chunkPage {
		return func(first int, after *string) chunkPage {
			answer := f.request(t, actor, hubCursors, map[string]any{"scope": scope, "terms": terms, "first": first, "after": after})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			var page chunkPage
			require.NoError(t, json.Unmarshal(answer.Data["library"], &page))
			require.Equal(t, expected, *page.TotalCount, "the total is the walk's length")
			return page
		}
	}
	shown := []uuid.UUID{newest, second, third, fourth, oldest}
	for _, viewer := range []app.ActorContext{{Anonymous: true}, f.stranger} {
		assertServedCursors(t, shown, []int{1, 2, 3, 4, 7}, ask(viewer, nil, nil, len(shown)))
	}
	platform := entity.PlatformID
	assertServedCursors(t, shown, []int{1, 2, 3, 4, 7}, ask(admin, &platform, []string{"Shown"}, len(shown)))
}

func TestHostedPackAndTemplatePickerUsesAccountDiscoveryOverHTTP(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newTemplatesFixture(t)
	var organization, account uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (g->>'organization_id')::uuid,(g->>'account_id')::uuid
 FROM create_organization($1,'Catalogue host',p_created_by=>$2) g`,
		"picker-"+uuid.NewString(), f.owner.Effective).Scan(&organization, &account))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate')`,
		f.member.Effective, organization)
	require.NoError(t, err)
	scopes := []string{"public", "own_organization", "direct_link"}
	packIDs, templateIDs := make([]uuid.UUID, 0, len(scopes)), make([]uuid.UUID, 0, len(scopes))
	for _, scope := range scopes {
		var pack, template uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO innovation_pack(id,listed,discovery_scope)
 VALUES(create_entity_with_profile('innovation_pack',$1,$2,$2,p_created_by=>$3),false,$4) RETURNING id`,
			account, "picker-"+uuid.NewString(), f.owner.Effective, scope).Scan(&pack))
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,$2,$2,p_created_by=>$3),'post') RETURNING id`,
			pack, "template-"+uuid.NewString(), f.owner.Effective).Scan(&template))
		packIDs, templateIDs = append(packIDs, pack), append(templateIDs, template)
	}
	const query = `query($type:LibraryItemType!,$account:UUID!){
 library(filter:{itemType:$type,scope:$account}){totalCount edges{node{id}}}
}`
	witness := func(actor app.ActorContext, typ string, want []uuid.UUID) {
		t.Helper()
		var result struct {
			TotalCount int
			Edges      []struct{ Node struct{ ID uuid.UUID } }
		}
		args := map[string]any{"type": typ, "account": account}
		samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
		for range cap(samples) {
			start := time.Now()
			response := f.request(t, actor, query, args)
			elapsed := time.Since(start)
			require.Empty(t, response.Errors)
			require.NoError(t, json.Unmarshal(response.Data["library"], &result))
			require.Equal(t, len(want), result.TotalCount)
			got := make([]uuid.UUID, len(result.Edges))
			for i, edge := range result.Edges {
				got[i] = edge.Node.ID
			}
			require.ElementsMatch(t, want, got)
			samples = append(samples, testkit.BudgetSample{SQLQueries: response.Extensions.SQLQueries, SQLControls: response.Extensions.SQLControls, Elapsed: elapsed})
		}
		testkit.AssertBudget(t, query, typ+" at the host account", samples)
	}
	witness(f.member, "INNOVATION_PACK", packIDs[:2])
	witness(f.stranger, "INNOVATION_PACK", packIDs[:1])
	witness(f.member, "TEMPLATE", templateIDs[:2])
	witness(f.stranger, "TEMPLATE", templateIDs[:1])
}
