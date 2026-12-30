package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// organizationProfileRelations is client-web's NativeOrganizationProfile (OrganizationProfile.v2.graphql) as
// its relation selections read it ($withRf3), with its own fragment. hosted is UNAVAILABLE for now; can,
// applicationForm and membership (:40-51) are left out.
const organizationProfileRelations = `fragment OrganizationProfileSpace on Space {
  id url isContentPublic
  about { displayName tagline card: facets(namespace: "profile", names: ["card"]) { namespace name value } }
}
query NativeOrganizationProfile($id: UUID!) {
  node(id: $id) {
    id
    ... on Organization {
      url website tags capabilities verification associateCount
      about {
        displayName tagline description location
        avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
        references: facets(namespace: "core") { namespace name value }
      }
      associates { id url about { displayName avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value } } }
      spacesLed { ...OrganizationProfileSpace }
      spacesMemberOf { ...OrganizationProfileSpace }
      admins { id }
      owners { id }
    }
  }
}`

const userProfileDocument = `query($id: UUID!) { node(id: $id) { id ... on User {
  about { displayName avatar: facets(namespace: "profile", names: ["avatar"]) { value } }
  organizations { roles organization { id associateCount } }
  memberships { roles joinedAt space { id } }
} } }`

type identified = struct{ ID uuid.UUID }

type profileUser struct {
	About struct{ DisplayName string }
	Orgs  []struct {
		Roles        []string
		Organization struct {
			ID             uuid.UUID
			AssociateCount *int
		}
	} `json:"organizations"`
	Memberships []struct {
		Roles    []string
		JoinedAt *string
		Space    identified
	}
}

type profileOrganization struct {
	AssociateCount            *int
	Associates                *[]identified
	SpacesLed, SpacesMemberOf []identified
	Admins, Owners            *[]identified
}

type profileAnswer struct {
	Data   json.RawMessage
	Errors []struct {
		Path       []any
		Extensions struct{ Code string }
	}
	Extensions struct {
		SQL int `json:"sqlQueries"`
	}
	accountReads int64
}

// relationTrace counts the relation statement beside the request's statement count.
type relationTrace struct {
	postgres.SQLTracer
	relations     atomic.Int64
	relationArgs  atomic.Pointer[[]any] // the last ActorPlatformFieldRows arguments
	accountReads  atomic.Int64          // ReadActorAccounts statements run
	forumReads    atomic.Int64
	standingReads atomic.Int64                            // ViewerOpenRequests statements run
	accountOwners atomic.Pointer[[]uuid.UUID]             // the owners the last ReadActorAccounts read
	accountHosted atomic.Pointer[[]uuid.UUID]             // the owners whose hosted it read
	page          atomic.Pointer[pgx.TraceQueryStartData] // the last ReadSubtreePage statement and its arguments
}

func (trace *relationTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch pgscope.StatementName(data.SQL) {
	case "ActorPlatformFieldRows":
		trace.relations.Add(1)
		trace.relationArgs.Store(&data.Args)
	case "ReadSubtreePage":
		trace.page.Store(&data)
	case "ReadForumPage":
		trace.forumReads.Add(1)
	case "ViewerOpenRequests":
		trace.standingReads.Add(1)
	case "ReadActorAccounts":
		if owners, ok := data.Args[0].([]uuid.UUID); ok {
			trace.accountReads.Add(1)
			trace.accountOwners.Store(&owners)
			hosted, _ := data.Args[1].([]uuid.UUID)
			trace.accountHosted.Store(&hosted)
		}
	}
	return trace.SQLTracer.TraceQueryStart(ctx, conn, data)
}

type profileFixture struct {
	*createSpaceFixture
	traced                                     *pgxpool.Pool
	server                                     http.Handler
	store                                      *postgres.Store
	trace                                      *relationTrace
	subject, hidden, operator, public, private uuid.UUID
}

// newProfileFixture: a subject user, associate of the organization, member of a public space and lead of a private one;
// a second associate; the organization a member of the public space and lead of the private one; and the platform
// admin, holding every platform administration role.
func newProfileFixture(t *testing.T) *profileFixture {
	f := &profileFixture{createSpaceFixture: newCreateSpaceFixture(t), trace: &relationTrace{}}
	ctx := t.Context()
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = f.trace
	traced, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	f.traced = traced
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	f.store = store
	f.server = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store},
			ActorDirectory: &app.ActorDirectory{Repo: store, Reader: store}, Viewer: &app.ViewerService{Reader: store, Accounts: store},
			Membership: &app.MembershipService{Repository: store, Repo: store, Reader: store}, DeletePreflight: &app.DeletePreflightService{Repo: store, Reader: store}}}}), true, false)
	f.subject, _ = inviteUser(t, f.pool, "Profiled subject")
	f.hidden, _ = inviteUser(t, f.pool, "Second associate")
	f.operator, _ = inviteUser(t, f.pool, "Platform admin")
	f.public, f.private = f.space(t, "Public space", "public"), f.space(t, "Private space", "private")
	f.hold(t, f.subject, f.private, "member") // joined before the lead role: joinedAt is the earliest grant
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES
 ($1,$3,'associate'),($2,$3,'associate'),($1,$4,'member'),($1,$5,'lead'),($3,$4,'member'),($3,$5,'lead')`,
		f.subject, f.hidden, f.org, f.public, f.private)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT $1,platform_id(),r::public.authz_credential_role
 FROM unnest('{users-admin,support,content-full-access,resource-admin,roles-admin,settings-admin,operations-admin,license-manager,spaces-reader}'::text[]) r`, f.operator)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE organization SET legal_name='Legal name',domain='example.test',website='https://example.test',
 contact_email='org@example.test',verification_state='verification_pending' WHERE id=$1`, f.org)
	require.NoError(t, err)
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.NoError(t, store.WithLinks(app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core}),
		func(ctx context.Context, links app.LinkRepository, _ app.Guard) error {
			name := "capabilities"
			return links.(interface {
				SetLabels(context.Context, app.SetLabelsInput) error
			}).SetLabels(ctx, app.SetLabelsInput{Entity: f.org, Name: &name, Values: []string{"research", "consulting"}})
		}))
	return f
}

func (f *profileFixture) space(t *testing.T, name, privacy string) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,$2,$3::jsonb,$4,$5)`, "p-"+uuid.NewString()[:8], name,
		strings.Replace(inviteSpaceFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"`+map[string]string{"public": "inherit", "private": "closed"}[privacy]+`"`, 1), f.account, f.admin).Scan(&id))
	return id
}

func (f *profileFixture) organization(t *testing.T, name string) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_organization($1,$2,p_created_by=>$3,p_creator_roles=>false)->>'organization_id')::uuid`, "o-"+uuid.NewString()[:8], name, f.admin).Scan(&id))
	return id
}

func (f *profileFixture) hold(t *testing.T, actor, resource uuid.UUID, role string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3::text::public.authz_credential_role)`, actor, resource, role)
	require.NoError(t, err)
}

func TestPrivateSpaceLinkRolesFollowTheFaceTierOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	ctx := t.Context()
	var agent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Private agent','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`,
		f.account, f.admin).Scan(&agent))
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'admins_only')::authz_scalar
 WHERE entity_id=$1 AND fact_id='who_may_read'`, agent)
	require.NoError(t, err)
	tag, err := f.pool.Exec(ctx, `INSERT INTO link(owner_entity_id,role,uri,sort_order)
 SELECT o.id,t.id,'https://example.test/'||t.name,0
 FROM unnest($1::uuid[]) o(id) CROSS JOIN attribute_type t
 WHERE t.namespace='core.link_role' AND t.name IN ('reference','linkedin','guidelines')`, []uuid.UUID{f.private, agent, f.subject})
	require.NoError(t, err)
	require.EqualValues(t, 9, tag.RowsAffected())

	const query = `query($space:UUID!,$agent:UUID!,$user:UUID!){
 space:node(id:$space){... on Space{can{read} links{role} about{...links}}}
 agent:node(id:$agent){... on Agent{can{read} about{...links}}}
 user:node(id:$user){... on User{can{read} links{role} about{...links}}}
 }
 fragment links on About { facets(namespace:"core",names:["link_role.reference","link_role.linkedin","link_role.guidelines"]){name value} }`
	response, _ := f.ask(t, nil, query, map[string]any{"space": f.private, "agent": agent, "user": f.subject})
	require.Empty(t, response.Errors)
	var nodes map[string]struct {
		Can   *struct{ Read bool }
		Links []struct{ Role string }
		About struct{ Facets metaResponseFacets }
	}
	require.NoError(t, json.Unmarshal(response.Data, &nodes))
	for _, kind := range []string{"space", "agent", "user"} {
		node := nodes[kind]
		require.NotNil(t, node.Can, kind)
		require.False(t, node.Can.Read, kind)
	}
	space := nodes["space"]
	roles := make([]string, 0, len(space.Links))
	facets := make([]string, 0, len(space.About.Facets))
	for _, link := range space.Links {
		roles = append(roles, link.Role)
	}
	for _, facet := range space.About.Facets {
		require.NotEmpty(t, facet.Value)
		facets = append(facets, facet.Name)
	}
	require.ElementsMatch(t, []string{"reference", "linkedin", "guidelines"}, roles)
	require.ElementsMatch(t, []string{"link_role.reference", "link_role.linkedin", "link_role.guidelines"}, facets)
	require.Empty(t, nodes["user"].Links)
	require.Empty(t, nodes["user"].About.Facets)
	require.Empty(t, nodes["agent"].About.Facets)
	refused, _ := f.ask(t, nil, `query($agent:UUID!){node(id:$agent){... on Agent{links{role}}}}`, map[string]any{"agent": agent})
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "UNAVAILABLE", refused.Errors[0].Extensions.Code)
}

// ask runs a document as the viewer (nil is anonymous) after one warm-up, so the counts exclude a cold connection's codec
// load, and returns the answer and statement counts for the measured request.
func (f *profileFixture) ask(t *testing.T, viewer *uuid.UUID, document string, variables map[string]any) (profileAnswer, int64) {
	t.Helper()
	actor := app.ActorContext{Anonymous: true}
	if viewer != nil {
		actor = app.ActorContext{Requester: *viewer, Effective: *viewer, Authentication: app.SessionInfo{Authenticated: true}}
	}
	body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
	require.NoError(t, err)
	var result profileAnswer
	var relations int64
	for range 2 {
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		beforeRelations, beforeAccounts := f.trace.relations.Load(), f.trace.accountReads.Load()
		f.server.ServeHTTP(response, request)
		relations = f.trace.relations.Load() - beforeRelations
		result = profileAnswer{accountReads: f.trace.accountReads.Load() - beforeAccounts}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	}
	return result, relations
}

func nodeOf[T any](t *testing.T, answer profileAnswer) T {
	t.Helper()
	var data struct{ Node T }
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	return data.Node
}

func idsOf(rows []identified) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

// User.organizations and User.memberships: each with its roles, a
// membership with joinedAt, under the field's verdict; refused, both answer [] and the face stays.
func TestUserProfileOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	anonymous, relations := f.ask(t, nil, userProfileDocument, map[string]any{"id": f.subject})
	require.Empty(t, anonymous.Errors)
	refused := nodeOf[profileUser](t, anonymous)
	require.Equal(t, "Profiled subject", refused.About.DisplayName, "the face is returned")
	require.NotNil(t, refused.Orgs)
	require.Empty(t, refused.Orgs)
	require.NotNil(t, refused.Memberships)
	require.Empty(t, refused.Memberships)
	require.EqualValues(t, 1, relations)
	for name, viewer := range map[string]uuid.UUID{"member": f.member, "platform admin": f.operator, "self": f.subject} {
		t.Run(name, func(t *testing.T) {
			answer, relations := f.ask(t, &viewer, userProfileDocument, map[string]any{"id": f.subject})
			require.Empty(t, answer.Errors)
			require.EqualValues(t, 1, relations, "one relation statement for the root")
			require.Equal(t, 3, answer.Extensions.SQL, "SET, the relation rows and the one page of the node and what they list")
			user := nodeOf[profileUser](t, answer)
			require.Len(t, user.Orgs, 1)
			require.Equal(t, []string{"associate"}, user.Orgs[0].Roles)
			require.Equal(t, f.org, user.Orgs[0].Organization.ID)
			require.Equal(t, 2, *user.Orgs[0].Organization.AssociateCount, "the listed organization's count rides the relation statement")
			roles, joined := map[uuid.UUID][]string{}, map[uuid.UUID]time.Time{}
			for _, m := range user.Memberships {
				require.NotNil(t, m.JoinedAt)
				roles[m.Space.ID] = m.Roles
				at, err := time.Parse(time.RFC3339Nano, *m.JoinedAt)
				require.NoError(t, err)
				joined[m.Space.ID] = at
			}
			var member time.Time
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT created_at FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`,
				f.subject, f.private).Scan(&member))
			require.True(t, member.Equal(joined[f.private]), "joinedAt is the earliest live role, the member grant before the lead")
			// the seeded READ_META lists a private active space's face to every registered viewer, as its explorer card
			require.Equal(t, map[uuid.UUID][]string{f.public: {"member"}, f.private: {"lead", "member"}}, roles)
			if viewer == f.subject { // the viewer selecting only relation fields still answers its actor
				answer, relations := f.ask(t, &viewer, `{viewer{actor{... on User{organizations{roles}}}}}`, nil)
				require.Empty(t, answer.Errors)
				require.EqualValues(t, 1, relations)
				require.JSONEq(t, `{"viewer":{"actor":{"organizations":[{"roles":["associate"]}]}}}`, string(answer.Data))
				// listed faces selecting only a detail field are still read, never an empty list
				answer, _ = f.ask(t, &viewer, `query($id:UUID!){node(id:$id){... on User{organizations{organization{website}}}}}`, map[string]any{"id": f.subject})
				require.Empty(t, answer.Errors)
				require.JSONEq(t, `{"node":{"organizations":[{"organization":{"website":"https://example.test"}}]}}`, string(answer.Data))
			}
		})
	}
}

// Organization relations: associates and associateCount under their verdicts, the
// count over the readable associates only; spacesLed and spacesMemberOf disjoint; admins and owners under READ_USERS;
// the detail fields under their own privileges.
func TestOrganizationProfileOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	for name, viewer := range map[string]*uuid.UUID{"anonymous": nil, "registered": &f.outsider, "platform admin": &f.operator, "org admin": &f.admin} {
		t.Run(name, func(t *testing.T) {
			answer, relations := f.ask(t, viewer, organizationProfileRelations, map[string]any{"id": f.org})
			require.Empty(t, answer.Errors)
			require.EqualValues(t, 1, relations)
			require.Equal(t, 3, answer.Extensions.SQL, "SET, the relation rows and the one page of the node and what they list")
			org := nodeOf[profileOrganization](t, answer)
			require.Equal(t, []uuid.UUID{f.private}, idsOf(org.SpacesLed))
			require.Equal(t, []uuid.UUID{f.public}, idsOf(org.SpacesMemberOf), "a led space is not also listed as a membership")
			if viewer == nil {
				require.Nil(t, org.Admins, "READ_USERS on the organization refused")
				require.Nil(t, org.Owners)
				require.Nil(t, org.Associates, "READ_USERS on the organization refused")
				require.Equal(t, 0, *org.AssociateCount, "an associate the caller may not READ is not counted")
				return
			}
			for role, got := range map[string]*[]identified{"admin": org.Admins, "owner": org.Owners} {
				var want []uuid.UUID
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(actor_id),'{}') FROM credential WHERE resource_id=$1
 AND role::text=$2 AND (expires_at IS NULL OR expires_at>now())`, f.org, role).Scan(&want))
				require.NotNil(t, got, role)
				require.ElementsMatch(t, want, idsOf(*got), "the organization's live %s holders", role)
			}
			require.ElementsMatch(t, []uuid.UUID{f.subject, f.hidden}, idsOf(*org.Associates))
			require.Len(t, *org.Associates, *org.AssociateCount, "the count equals the readable associates")
		})
	}
	// website, verification, domain and contactEmail under READ_ORGANIZATION_DETAILS, legalName under UPDATE,
	// capabilities under READ_META, each as declared
	const details = `"website":"https://example.test","verification":"PENDING","domain":"example.test","contactEmail":"org@example.test"`
	for name, c := range map[string]struct {
		viewer *uuid.UUID
		want   string
	}{
		"anonymous":      {nil, `"website":null,"verification":null,"domain":null,"contactEmail":null,"legalName":null`},
		"registered":     {&f.outsider, details + `,"legalName":null`},
		"platform admin": {&f.operator, details + `,"legalName":"Legal name"`},
		"org admin":      {&f.admin, details + `,"legalName":"Legal name"`},
	} {
		answer, relations := f.ask(t, c.viewer, `query($id:UUID!){node(id:$id){... on Organization{website verification domain contactEmail legalName capabilities}}}`,
			map[string]any{"id": f.org})
		require.Empty(t, answer.Errors, name)
		require.EqualValues(t, 1, relations, "the detail values ride the relation statement")
		require.JSONEq(t, `{"node":{`+c.want+`,"capabilities":["research","consulting"]}}`, string(answer.Data), name)
	}
}

func TestContributorKnowledgeBaseChildPrivilegesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	var agent, knowledgeBase uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (graph->>'agent_id')::uuid,(graph->>'knowledge_base_id')::uuid
	 FROM create_agent_graph($1,NULL,'Contributor with a knowledge base','generic','{}','owned',p_created_by=>$2) graph`,
		f.account, f.admin).Scan(&agent, &knowledgeBase))
	const document = `query($root:UUID!){
		subtree(root:$root,maxDepth:1,types:["knowledge_base"],first:1){
			edges{node{id ... on GenericNode{privileges}}}
		}
	}`
	read := func(viewer *uuid.UUID) profileAnswer {
		t.Helper()
		answer, _ := f.ask(t, viewer, document, map[string]any{"root": agent})
		require.Empty(t, answer.Errors)
		return answer
	}
	host := read(&f.admin)
	var page struct {
		Subtree struct {
			Edges []struct {
				Node struct {
					ID         uuid.UUID
					Privileges []string
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(host.Data, &page))
	require.Len(t, page.Subtree.Edges, 1)
	child := page.Subtree.Edges[0].Node
	require.Equal(t, knowledgeBase, child.ID)
	require.Contains(t, child.Privileges, "CREATE_CALLOUT")
	require.JSONEq(t, `{"subtree":{"edges":[]}}`, string(read(&f.outsider).Data))
}

// User.hosted and Organization.hosted ride the relation statement under (hosted,READ) on
// the actor: the account's spaces at their faces, its VCs, packs and hubs at their faces inside the discovery scope
// (public, or own_organization for the host and its associates, admins and owners),
// never direct_link, whoever may READ a VC (legacy account.lookup.service.ts:124-149).
func TestProfileHostedDiscoveryOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	vc := func(scope, reader string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,$2,'generic','{}','none',p_created_by=>$3)->>'agent_id')::uuid`,
			f.account, "VC "+scope, f.admin).Scan(&id))
		_, err := f.pool.Exec(ctx, `UPDATE agent SET discovery_scope=$2::text::public.discovery_scope WHERE id=$1`, id, scope)
		require.NoError(t, err)
		tag, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2::text)::authz_scalar
 WHERE entity_id=$1 AND fact_id='who_may_read'`, id, reader)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		return id
	}
	// the listed VCs' who_may_read differs from their discovery scope, so READ would list another set
	publicVC, ownVC, directVC := vc("public", "admins_only"), vc("own_organization", "host_community"), vc("direct_link", "everyone")
	spaceMember, _ := inviteUser(t, f.pool, "Host space member")
	f.hold(t, spaceMember, f.public, "member")
	var personal uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.subject).Scan(&personal))
	catalogue := func(kind string, account uuid.UUID, scope string) (id uuid.UUID) {
		handle := "c" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile($1::text::public.authz_entity_type,$2,$3,$4,p_created_by=>$5,
 p_detail=>jsonb_build_object('listed',true,'discovery_scope',$6::text)||CASE WHEN $1='innovation_hub' THEN jsonb_build_object('subdomain',$3::text) ELSE '{}' END)`,
			kind, account, handle, kind+" "+scope, f.admin, scope).Scan(&id))
		return id
	}
	public, own, direct := catalogue("innovation_pack", f.account, "public"), catalogue("innovation_pack", f.account, "own_organization"),
		catalogue("innovation_pack", f.account, "direct_link")
	hub, subjectPack := catalogue("innovation_hub", f.account, "direct_link"), catalogue("innovation_pack", personal, "own_organization")
	subjectHidden := catalogue("innovation_pack", personal, "direct_link")
	empty := f.organization(t, "Hosts nothing")
	usersAdmin, _ := inviteUser(t, f.pool, "Users admin")
	var guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Hosted guest',$1,now()+interval '1 hour')`, uuid.NewString()).Scan(&guest))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, usersAdmin)
	require.NoError(t, err)
	const document = `query($id:UUID!){node(id:$id){... on Organization{hosted{...H}} ... on User{hosted{...H}}}}
fragment H on HostedResources{spaces{id} agents{id} packs{__typename id} homepages{__typename id}}`
	type hosted struct {
		Hosted *struct{ Spaces, Agents, Packs, Homepages []identified }
	}
	for _, c := range []struct {
		name                  string
		viewer                *uuid.UUID
		actor                 uuid.UUID
		spaces, agents, packs []uuid.UUID
		homepages             []uuid.UUID
	}{
		{"organization admin: every item, direct_link included", &f.admin, f.org, []uuid.UUID{f.public, f.private}, []uuid.UUID{publicVC, ownVC, directVC}, []uuid.UUID{public, own, direct}, []uuid.UUID{hub}},
		{"associate: own_organization items", &f.subject, f.org, []uuid.UUID{f.public, f.private}, []uuid.UUID{publicVC, ownVC}, []uuid.UUID{public, own}, []uuid.UUID{hub}},
		{"associate outside the host spaces: own_organization items", &f.hidden, f.org, []uuid.UUID{f.public, f.private}, []uuid.UUID{publicVC, ownVC}, []uuid.UUID{public, own}, []uuid.UUID{hub}},
		{"host space member, not associated: public items and the hub", &spaceMember, f.org, []uuid.UUID{f.public, f.private}, []uuid.UUID{publicVC}, []uuid.UUID{public}, []uuid.UUID{hub}},
		{"registered outsider: public items and the hub", &f.outsider, f.org, []uuid.UUID{f.public, f.private}, []uuid.UUID{publicVC}, []uuid.UUID{public}, []uuid.UUID{hub}},
		{"the user's own packs, direct_link included", &f.subject, f.subject, nil, nil, []uuid.UUID{subjectPack, subjectHidden}, nil},
		{"a platform users admin reads the account: every pack", &usersAdmin, f.subject, nil, nil, []uuid.UUID{subjectPack, subjectHidden}, nil},
		{"another user's own_organization and direct_link packs are omitted", &f.outsider, f.subject, nil, nil, nil, nil},
		{"an authorized empty list", &f.outsider, empty, nil, nil, nil, nil},
	} {
		answer, relations := f.ask(t, c.viewer, document, map[string]any{"id": c.actor})
		require.Empty(t, answer.Errors, c.name)
		require.EqualValues(t, 1, relations, c.name)
		require.Equal(t, c.viewer == nil, (*f.trace.relationArgs.Load())[3], "%s: signed out, the account privilege is not asked", c.name)
		require.Equal(t, 3, answer.Extensions.SQL, "%s: SET, the relation rows, the one page", c.name)
		got := nodeOf[hosted](t, answer).Hosted
		require.NotNil(t, got, c.name)
		require.ElementsMatch(t, c.spaces, idsOf(got.Spaces), c.name)
		require.ElementsMatch(t, c.agents, idsOf(got.Agents), c.name)
		require.ElementsMatch(t, c.packs, idsOf(got.Packs), c.name)
		require.ElementsMatch(t, c.homepages, idsOf(got.Homepages), c.name)
	}
	// hosted rides the relation statement a profile already runs: beside a relation field, and alone, the same 3 sends
	for _, shape := range []string{`associates{id}`, `associates{id} hosted{packs{id}}`, `hosted{packs{id}}`} {
		answer, relations := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Organization{`+shape+`}}}`, map[string]any{"id": f.org})
		require.Empty(t, answer.Errors, shape)
		require.EqualValues(t, 1, relations, shape)
		require.Equal(t, 3, answer.Extensions.SQL, shape)
	}
	// the signed-out skip of the account privilege holds only while no rule gives the anonymous actor READ_ACTOR_ACCOUNT
	anonymous := app.WithActor(ctx, app.ActorContext{Requester: entity.AnonymousActorID, Effective: entity.AnonymousActorID, Anonymous: true})
	for _, profile := range []uuid.UUID{f.org, f.subject, f.operator} {
		allowed, err := f.store.Credentials().HasPrivilege(anonymous, entity.AnonymousActorID, profile, "READ_ACTOR_ACCOUNT")
		require.NoError(t, err)
		require.False(t, allowed, "the anonymous actor reads no account")
	}
	admin := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	allowed, err := f.store.Credentials().HasPrivilege(admin, f.admin, f.org, "READ_ACTOR_ACCOUNT")
	require.NoError(t, err)
	require.True(t, allowed, "the privilege exists and the organization's admin holds it")
	for _, viewer := range []struct {
		name string
		id   *uuid.UUID
	}{{"signed-out", nil}, {"guest", &guest}} {
		t.Run(viewer.name, func(t *testing.T) {
			for _, profile := range []uuid.UUID{f.org, f.subject} {
				answer, relations := f.ask(t, viewer.id, document, map[string]any{"id": profile})
				require.Empty(t, answer.Errors)
				require.EqualValues(t, 1, relations)
				require.Equal(t, viewer.id == nil, (*f.trace.relationArgs.Load())[3], "only a signed-out caller skips the account privilege")
				require.Equal(t, 3, answer.Extensions.SQL)
				require.JSONEq(t, `{"node":{"hosted":null}}`, string(answer.Data))
			}
		})
	}
	answer, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Organization{hosted{packs{__typename}}}}}`, map[string]any{"id": f.org})
	require.Contains(t, string(answer.Data), `"InnovationPack"`)
	answer, _ = f.ask(t, &f.outsider, `query($id:UUID!){node(id:$id){... on Organization{hosted{agents{about{displayName}}}}}}`, map[string]any{"id": f.org})
	require.Empty(t, answer.Errors)
	require.JSONEq(t, `{"node":{"hosted":{"agents":[{"about":{"displayName":"VC public"}}]}}}`, string(answer.Data), "an admins_only VC listed at its face")
	// the admitted Account tab stays unfiltered: a license manager who may READ only the direct-link VC sees all three
	manager, _ := inviteUser(t, f.pool, "License manager")
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`, manager)
	require.NoError(t, err)
	answer, _ = f.ask(t, &manager, `query($id:UUID!){node(id:$id){... on Organization{account{hosted{agents{id}}}}}}`, map[string]any{"id": f.org})
	require.Empty(t, answer.Errors)
	type tab struct {
		Account struct{ Hosted struct{ Agents []identified } }
	}
	require.ElementsMatch(t, []uuid.UUID{publicVC, ownVC, directVC}, idsOf(nodeOf[tab](t, answer).Account.Hosted.Agents))
}

// The user profile reads 3 statements whatever its organization and space count.
func TestUserProfileStatements(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	busy, _ := inviteUser(t, f.pool, "Busy user")
	for i := range 8 {
		f.hold(t, busy, f.organization(t, fmt.Sprint("Org ", i)), "associate")
	}
	for i := range 12 {
		f.hold(t, busy, f.space(t, fmt.Sprint("Space ", i), "public"), "member")
	}
	for user, counts := range map[uuid.UUID][2]int{busy: {8, 12}, f.subject: {1, 2}} {
		answer, relations := f.ask(t, &f.member, userProfileDocument, map[string]any{"id": user})
		require.Empty(t, answer.Errors)
		profile := nodeOf[profileUser](t, answer)
		require.Len(t, profile.Orgs, counts[0])
		require.Len(t, profile.Memberships, counts[1])
		require.EqualValues(t, 1, relations)
		require.Equal(t, 3, answer.Extensions.SQL)
	}
}

// One relation batch per root: a mixed actors(ids) page with aliased relation fields
// reads the relation statement once, and two node roots each read their own.
func TestActorFaceBatchOnePerRoot(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	users, orgs := make([]uuid.UUID, 0, 5), make([]uuid.UUID, 0, 5)
	users, orgs = append(users, f.subject, f.hidden), append(orgs, f.org)
	for i := range 3 {
		user, _ := inviteUser(t, f.pool, fmt.Sprint("Batch user ", i))
		users = append(users, user)
	}
	for i := range 4 {
		org := f.organization(t, fmt.Sprint("Batch org ", i))
		f.hold(t, users[i+1], org, "associate")
		orgs = append(orgs, org)
	}
	const page = `query($ids:[UUID!]!){actors(filter:{ids:$ids}, first: 20){edges{node{id
 ... on User { orgsA: organizations { roles } orgsB: organizations { organization { id associateCount } } }
 ... on Organization { associates { id } } }}}}`
	answer, relations := f.ask(t, &f.member, page, map[string]any{"ids": append(append([]uuid.UUID{}, users...), orgs...)})
	require.Empty(t, answer.Errors)
	var data struct {
		Actors struct {
			Edges []struct {
				Node struct {
					ID         uuid.UUID
					OrgsA      []struct{ Roles []string }
					OrgsB      []struct{ Organization struct{ AssociateCount *int } }
					Associates *[]identified
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	require.Len(t, data.Actors.Edges, 10)
	for _, edge := range data.Actors.Edges {
		switch edge.Node.ID {
		case f.subject:
			require.Equal(t, []string{"associate"}, edge.Node.OrgsA[0].Roles)
			require.Equal(t, 2, *edge.Node.OrgsB[0].Organization.AssociateCount)
		case f.org:
			require.Len(t, *edge.Node.Associates, 2)
		}
	}
	require.EqualValues(t, 1, relations, "one relation statement for users and organizations alike")
	require.Equal(t, 3, answer.Extensions.SQL, "SET, the relation rows and one face page")
	aliased, relations := f.ask(t, &f.member, `query($u:UUID!,$o:UUID!){a: node(id:$u){... on User{organizations{roles}}} b: node(id:$o){... on Organization{associateCount}}}`,
		map[string]any{"u": f.subject, "o": f.org})
	require.Empty(t, aliased.Errors)
	require.EqualValues(t, 2, relations, "each root reads its own batch")
}

// Nesting: the listed organizations' relation fields ride the root's one relation statement; a revisit
// of User relations below them answers the not-built marker and the rest is served.
func TestNestedRevisitStatements(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	nested, _ := inviteUser(t, f.pool, "Nested user")
	for i := range 3 {
		org := f.organization(t, fmt.Sprint("Nested org ", i))
		f.hold(t, nested, org, "associate")
		for j := range 9 {
			associate, _ := inviteUser(t, f.pool, fmt.Sprint("Associate ", i, j))
			f.hold(t, associate, org, "associate")
		}
	}
	answer, relations := f.ask(t, &f.member, `query($id:UUID!){node(id:$id){... on User{organizations{organization{associateCount associates{about{displayName}}}}}}}`,
		map[string]any{"id": nested})
	require.Empty(t, answer.Errors)
	type listed struct {
		Organizations []struct {
			Organization struct {
				AssociateCount int
				Associates     []struct{ About struct{ DisplayName string } }
			}
		}
	}
	user := nodeOf[listed](t, answer)
	require.Len(t, user.Organizations, 3)
	for _, row := range user.Organizations {
		require.Equal(t, 10, row.Organization.AssociateCount)
		require.Len(t, row.Organization.Associates, 10)
		for _, associate := range row.Organization.Associates {
			require.NotEmpty(t, associate.About.DisplayName, "each listed associate's face is on the page")
		}
	}
	require.EqualValues(t, 1, relations)
	require.Equal(t, 3, answer.Extensions.SQL, "SET, the relation rows and the one page of the node and what they list")
	revisit, relations := f.ask(t, &f.member, `query($id:UUID!){node(id:$id){... on User{organizations{organization{associates{id organizations{roles} memberships{roles}}}}}}}`,
		map[string]any{"id": nested})
	require.EqualValues(t, 1, relations, "a revisit builds no second batch")
	deeper, _ := f.ask(t, &f.member, `query($id:UUID!){node(id:$id){... on User{organizations{organization{associates{organizations{organization{website}}}}}}}}`,
		map[string]any{"id": nested})
	require.NotEmpty(t, deeper.Errors, "the revisit below the listed targets is the marker, never an empty list")
	require.Equal(t, "UNAVAILABLE", deeper.Errors[0].Extensions.Code)
	require.NotEmpty(t, revisit.Errors)
	for _, problem := range revisit.Errors {
		require.Equal(t, "UNAVAILABLE", problem.Extensions.Code)
		require.Contains(t, []any{"organizations", "memberships"}, problem.Path[len(problem.Path)-1])
	}
	// User.organizations is non-null, so the marker nulls its associates list; the organizations around it are served
	require.Len(t, nodeOf[listed](t, revisit).Organizations, 3)
}

// Every profile relation read fails closed when one of its statements fails: a real database state, a relation
// or column only that statement reads made unreadable, refuses the root with INTERNAL and serves nothing in its place.
func TestReadsFailClosed(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')`, f.member, f.public)
	require.NoError(t, err)
	var child uuid.UUID // a child space blocks deleting the private space and is its sample
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Child space',$3::jsonb,$4,$5)`, f.private, "c-"+uuid.NewString()[:8],
		inviteSpaceFacts, nil, f.admin).Scan(&child))
	for _, c := range []struct {
		name, breaks, restores string
		viewer                 uuid.UUID
		documents              []string
	}{
		{"the relation statement", `ALTER TABLE entity_type_config RENAME COLUMN platform_read_fields TO platform_read_fields_broken`,
			`ALTER TABLE entity_type_config RENAME COLUMN platform_read_fields_broken TO platform_read_fields`, f.member, []string{
				`{node(id:"` + f.subject.String() + `"){... on User{organizations{roles}}}}`,
				`{actors(filter:{ids:["` + f.subject.String() + `"]}){edges{node{... on User{organizations{roles}}}}}}`,
				`{members(resource:"` + f.public.String() + `",first:5){edges{node{actor{... on User{organizations{roles}}}}}}}`,
				`{viewer{actor{... on User{organizations{roles}}}}}`,
			}},
		{"the account statement", `ALTER TABLE plan_assignment RENAME COLUMN external_ref TO external_ref_broken`,
			`ALTER TABLE plan_assignment RENAME COLUMN external_ref_broken TO external_ref`, f.admin, []string{
				`{node(id:"` + f.org.String() + `"){... on Organization{account{canAcceptTransfer}}}}`,
				`{members(resource:"` + f.public.String() + `",first:5){edges{node{actor{... on User{account{canAcceptTransfer}}}}}}}`,
				`{viewer{account{canAcceptTransfer}}}`,
			}},
		{"the delete planner statement", `ALTER TABLE delete_blocker_kind RENAME TO delete_blocker_kind_broken`,
			`ALTER TABLE delete_blocker_kind_broken RENAME TO delete_blocker_kind`, f.admin, []string{
				`{deletePreflight(id:"` + f.org.String() + `"){allowed}}`,
			}},
		{"the requests page statement", `ALTER TABLE membership_request RENAME TO membership_request_broken`,
			`ALTER TABLE membership_request_broken RENAME TO membership_request`, f.member, []string{
				`{requests(resource:"` + f.public.String() + `",first:5){totalCount}}`,
			}},
		{"the listed faces' page", `ALTER TABLE profile RENAME COLUMN tagline TO tagline_broken`,
			`ALTER TABLE profile RENAME COLUMN tagline_broken TO tagline`, f.subject, []string{
				`{node(id:"` + f.subject.String() + `"){id ... on User{memberships{space{about{tagline}}}}}}`,
			}},
		{"the blocker samples' page", `ALTER TABLE profile RENAME COLUMN tagline TO tagline_broken`,
			`ALTER TABLE profile RENAME COLUMN tagline_broken TO tagline`, f.admin, []string{
				`{deletePreflight(id:"` + f.private.String() + `"){blockers{samples{node{... on Space{about{tagline}}}}}}}`,
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := f.pool.Exec(t.Context(), c.breaks)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := f.pool.Exec(context.WithoutCancel(t.Context()), c.restores)
				require.NoError(t, err)
			})
			for _, document := range c.documents {
				answer, _ := f.ask(t, &c.viewer, document, nil)
				require.NotEmpty(t, answer.Errors, document+" => "+string(answer.Data))
				require.Equal(t, "INTERNAL", answer.Errors[0].Extensions.Code, document)
			}
		})
	}
}

// Relation lists are ordered by display name then id, where that disagrees with id order: each later
// target sorts first by name.
func TestRelationListsOrderByDisplayName(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	user, _ := inviteUser(t, f.pool, "Ordered user")
	zulu, alpha := f.organization(t, "Zulu organization"), f.organization(t, "Alpha organization")
	f.hold(t, user, zulu, "associate")
	f.hold(t, user, alpha, "associate")
	zed, _ := inviteUser(t, f.pool, "Zed associate")
	abe, _ := inviteUser(t, f.pool, "Abe associate")
	f.hold(t, zed, alpha, "associate")
	f.hold(t, abe, alpha, "associate")
	answer, _ := f.ask(t, &f.member, `query($id:UUID!){node(id:$id){... on User{organizations{organization{id associates{id}}}}}}`,
		map[string]any{"id": user})
	require.Empty(t, answer.Errors)
	data := nodeOf[struct {
		Organizations []struct {
			Organization struct {
				ID         uuid.UUID
				Associates []identified
			}
		}
	}](t, answer)
	require.Len(t, data.Organizations, 2)
	require.Equal(t, []uuid.UUID{alpha, zulu}, []uuid.UUID{data.Organizations[0].Organization.ID, data.Organizations[1].Organization.ID})
	require.Equal(t, []uuid.UUID{abe, user, zed}, idsOf(data.Organizations[0].Organization.Associates), "Abe, Ordered, Zed")
}

// A listed space is faced under its READ_META. The seeded rule lists a private space's face to anonymous
// (TestOrganizationProfileOverHTTP); here the test's own database withholds that rule, and the private space is absent.
func TestListedSpaceNeedsReadMeta(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	tag, err := f.pool.Exec(t.Context(), `DELETE FROM grant_rule g USING criterion c WHERE c.id=g.criterion AND g.target_type='space'
 AND g.privilege='READ_META' AND c.subject_match='audience' AND c.audience='anonymous'`)
	require.NoError(t, err)
	require.Positive(t, tag.RowsAffected(), "the seeded anonymous READ_META on spaces")
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.traced.Reset()
	answer, _ := f.ask(t, nil, organizationProfileRelations, map[string]any{"id": f.org})
	require.Empty(t, answer.Errors)
	org := nodeOf[profileOrganization](t, answer)
	require.Empty(t, org.SpacesLed, "the private space the organization leads is absent without READ_META")
	require.Equal(t, []uuid.UUID{f.public}, idsOf(org.SpacesMemberOf), "the public space stays listed")
}

// The ordinary directory decides each candidate's READ_META before its page boundary: a face the viewer
// may not read never takes a slot, and the continuation pages the readable faces only.
func TestDirectoryPagesReadableFaces(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	term := "Directory face " + uuid.NewString()[:6]
	orgs := make([]uuid.UUID, 0, 3)
	for i := range 3 {
		var org uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,$2,p_created_by=>$3,p_creator_roles=>false)->>'organization_id')::uuid`,
			"dir-"+uuid.NewString()[:8], fmt.Sprintf("%s org %d", term, i), f.operator).Scan(&org))
		orgs = append(orgs, org)
		inviteUser(t, f.pool, fmt.Sprintf("%s user %d", term, i)) // a user listed between each two organizations
	}
	viewer, _ := inviteUser(t, f.pool, "Directory viewer")
	// isolated: this database withholds READ and READ_META on users, so every matching user is a face the viewer cannot read
	_, err := f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE target_type='user' AND privilege IN ('READ','READ_META')`)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.traced.Reset()
	require.NoError(t, err)
	var after *string
	for _, want := range [][]uuid.UUID{orgs[:2], orgs[2:]} {
		answer, _ := f.ask(t, &viewer, `query($terms:String,$after:String){actors(filter:{types:["user","organization"],terms:$terms},first:2,after:$after){
 edges{node{id}} pageInfo{hasNextPage endCursor}}}`, map[string]any{"terms": term, "after": after})
		require.Empty(t, answer.Errors)
		var data struct {
			Actors struct {
				Edges    []struct{ Node identified }
				PageInfo struct {
					HasNextPage bool
					EndCursor   *string
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		got := make([]uuid.UUID, 0, len(data.Actors.Edges))
		for _, edge := range data.Actors.Edges {
			got = append(got, edge.Node.ID)
		}
		require.Equal(t, want, got, "a full page of readable faces")
		require.Equal(t, len(want) == 2, data.Actors.PageInfo.HasNextPage)
		after = data.Actors.PageInfo.EndCursor
	}
	// the directory's faces ride the root's one relation statement and its one face page
	answer, relations := f.ask(t, &viewer, `query($terms:String){actors(filter:{types:["organization"],terms:$terms},first:5){edges{node{
 ... on Organization{associateCount}}}}}`, map[string]any{"terms": term})
	require.Empty(t, answer.Errors, "never the not-built marker")
	require.EqualValues(t, 1, relations)
	require.Equal(t, 4, answer.Extensions.SQL, "SET, the directory page, the relation rows and one face page")
}

// The directory meets terms in an organization's display name and URL name for every caller, and in its contact email,
// domain and website only where the caller holds READ_ORGANIZATION_DETAILS on it (rule PAG-09; #322, #326): seeded for
// the registered audience, so a guest and a signed-out visitor never confirm those fields by searching them.
func TestDirectoryOrganizationSearchFields(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	token := "zq" + uuid.NewString()[:6]
	org := func(handle, name, domain, website, email string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,$2,p_domain=>$3,p_website=>$4,p_contact_email=>$5,
 p_created_by=>$6,p_creator_roles=>false)->>'organization_id')::uuid`, handle, name, domain, website, email, f.operator).Scan(&id))
		return id
	}
	byName := org("org-search-1", "Org search "+token, "org-search-1.test", "https://org-search-1.test", "contact@org-search-1.test")
	byHandle := org("org-search-"+token, "Org search 2", "org-search-2.test", "https://org-search-2.test", "contact@org-search-2.test")
	byEmail := org("org-search-3", "Org search 3", "org-search-3.test", "https://org-search-3.test", "contact-"+token+"@org-search-3.test")
	byDomain := org("org-search-4", "Org search 4", token+".test", "https://org-search-4.test", "contact@org-search-4.test")
	byWebsite := org("org-search-5", "Org search 5", "org-search-5.test", "https://www."+strings.ToUpper(token)+".test", "contact@org-search-5.test")
	var guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Directory guest',$1,now()+interval '1 hour')`, uuid.NewString()).Scan(&guest))
	search := func(viewer *uuid.UUID) []uuid.UUID {
		answer, _ := f.ask(t, viewer, `query($terms:String){actors(filter:{types:["organization"],terms:$terms}){edges{node{id}}}}`,
			map[string]any{"terms": strings.ToUpper(token)})
		require.Empty(t, answer.Errors)
		var data struct {
			Actors struct{ Edges []struct{ Node identified } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		got := make([]uuid.UUID, 0, len(data.Actors.Edges))
		for _, edge := range data.Actors.Edges {
			got = append(got, edge.Node.ID)
		}
		return got
	}
	named := []uuid.UUID{byName, byHandle}
	require.Equal(t, []uuid.UUID{byName, byHandle, byEmail, byDomain, byWebsite}, search(&f.outsider), "registered: every field")
	require.Equal(t, named, search(&guest), "guest: display name and URL name")
	require.Equal(t, named, search(nil), "signed out: display name and URL name")
	// each field matches under its own declared read privilege: re-declared to one a registered user lacks, website stops
	tag, err := f.pool.Exec(ctx, `UPDATE entity_type_config SET read_field_privileges=ARRAY(SELECT CASE WHEN p.field::text='website'
 THEN ROW(p.field,'PLATFORM_SETTINGS_ADMIN')::public.authz_read_field_privilege ELSE p END FROM unnest(read_field_privileges) p)
 WHERE entity_type='organization'`)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	f.pool.Reset()
	f.traced.Reset()
	require.Equal(t, []uuid.UUID{byName, byHandle, byEmail, byDomain}, search(&f.outsider), "website under a privilege the registered user lacks")
	// the match follows the privilege, not the audience: without its grant a registered user meets the names only
	tag, err = f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE target_type='organization' AND privilege='READ_ORGANIZATION_DETAILS'`)
	require.NoError(t, err)
	require.Positive(t, tag.RowsAffected(), "the seeded registered READ_ORGANIZATION_DETAILS")
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.traced.Reset()
	require.Equal(t, named, search(&f.outsider), "registered without READ_ORGANIZATION_DETAILS")
}

// A relation list is complete past the public page size: the node's listed ids are a keyed face set,
// bounded by their own number, never by the spaces list's page maximum.
func TestNodeListsPastPageSize(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	public := strings.Replace(inviteSpaceFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"inherit"`, 1)
	for batch := range (app.SpacesListLimit + 1 + 49) / 50 { // short statements: one long one grows its deferred checks
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,create_space_graph(platform_id(),'wide-'||g||'-'||left(gen_random_uuid()::text,6),'Wide space '||g,$2::jsonb,$3,$4),'member'
 FROM generate_series($5::int,least($5::int+49,$6::int)) g`, f.subject, public, f.account, f.admin, batch*50+1, app.SpacesListLimit+1)
		require.NoError(t, err)
	}
	answer, _ := f.ask(t, &f.subject, `query($id:UUID!){node(id:$id){... on User{memberships{space{id}}}}}`, map[string]any{"id": f.subject})
	require.Empty(t, answer.Errors)
	require.Len(t, nodeOf[struct{ Memberships []struct{ Space identified } }](t, answer).Memberships, app.SpacesListLimit+3, "every space, with the fixture's public and private ones")
}

// The directory lists an agent by its discovery scope, never by its READ: an own_organization one for its host and the
// host organization's associates, admins and owners, a direct_link one only for UPDATE on it (its account's admins and
// the platform roles that administer it).
func TestDirectoryAgentDiscoveryOverHTTP(t *testing.T) {
	f := newProfileFixture(t)
	ctx := t.Context()
	terms := "Scoped agent " + uuid.NewString()[:8]
	vc := func(account uuid.UUID, scope string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,$2,'generic','{}','none',p_created_by=>$3)->>'agent_id')::uuid`,
			account, terms+" "+scope, f.admin).Scan(&id))
		_, err := f.pool.Exec(ctx, `UPDATE agent SET discovery_scope=$2::text::public.discovery_scope WHERE id=$1`, id, scope)
		require.NoError(t, err)
		return id
	}
	var personal uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.subject).Scan(&personal))
	public, own, direct := vc(f.account, "public"), vc(f.account, "own_organization"), vc(f.account, "direct_link")
	mine, mineOwn := vc(personal, "direct_link"), vc(personal, "own_organization")
	spaceMember, _ := inviteUser(t, f.pool, "Host space member")
	f.hold(t, spaceMember, f.public, "member")
	var guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Directory guest',$1,now()+interval '1 hour')`, uuid.NewString()).Scan(&guest))
	const document = `query($terms:String){actors(filter:{types:["virtual_contributor"],terms:$terms}){edges{node{id}}}}`
	type listed struct {
		Actors struct{ Edges []struct{ Node identified } }
	}
	for _, c := range []struct {
		name   string
		viewer *uuid.UUID
		want   []uuid.UUID
	}{
		{"organization admin: its account's agents, direct_link included", &f.admin, []uuid.UUID{public, own, direct}},
		{"associate and personal host: the organization's own_organization one and its own", &f.subject, []uuid.UUID{public, own, mine, mineOwn}},
		{"associate: own_organization", &f.hidden, []uuid.UUID{public, own}},
		{"host space member, not associated: public", &spaceMember, []uuid.UUID{public}},
		{"registered outsider: public", &f.outsider, []uuid.UUID{public}},
		{"guest: public", &guest, []uuid.UUID{public}},
		{"anonymous: public", nil, []uuid.UUID{public}},
		{"platform administration roles: every one", &f.operator, []uuid.UUID{public, own, direct, mine, mineOwn}},
	} {
		answer, _ := f.ask(t, c.viewer, document, map[string]any{"terms": terms})
		require.Empty(t, answer.Errors, c.name)
		var data listed
		require.NoError(t, json.Unmarshal(answer.Data, &data), c.name)
		got := make([]uuid.UUID, 0, len(data.Actors.Edges))
		for _, edge := range data.Actors.Edges {
			got = append(got, edge.Node.ID)
		}
		require.Equal(t, c.want, got, c.name)
	}
	answer, _ := f.ask(t, &f.outsider, `query($id:[UUID!]){actors(filter:{ids:$id}){edges{node{id}}}}`, map[string]any{"id": []uuid.UUID{direct}})
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), direct.String(), "the scope filters the listing, never READ")
}
