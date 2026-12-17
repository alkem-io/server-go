package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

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
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const setRolesMutation = `mutation SetRoles($resource: UUID!, $actor: UUID!, $roles: [String!]!) {
 setRoles(resource: $resource, actor: $actor, roles: $roles) {
  node { id entityType }
  viewer { id }
 }
}`

type setRolesResponse struct {
	Data *struct {
		SetRoles struct {
			Node *struct {
				ID uuid.UUID `json:"id"`
			} `json:"node"`
			Viewer struct {
				ID uuid.UUID `json:"id"`
			} `json:"viewer"`
		} `json:"setRoles"`
	} `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code  string `json:"code"`
			Role  string `json:"role"`
			Limit int    `json:"limit"`
		} `json:"extensions"`
	} `json:"errors"`
}

type setRolesFixture struct {
	pool                                      *pgxpool.Pool
	handler                                   http.Handler
	admin, member, outsider, stranger, oowner uuid.UUID
	space, subspace, room, org, orgAccount    uuid.UUID
}

const setRolesSpaceFacts = `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT $1,'space',f.key::authz_fact_name,CASE jsonb_typeof(f.value)
  WHEN 'boolean' THEN ROW('boolean',f.value::boolean,NULL,NULL)::authz_scalar
  ELSE ROW('string',NULL,NULL,f.value#>>'{}')::authz_scalar END
 FROM jsonb_each('{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false}'::jsonb||$2::jsonb) f`

func newSetRolesFixture(t *testing.T) *setRolesFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	f := &setRolesFixture{pool: pool}
	user := func(name string) (uuid.UUID, uuid.UUID) {
		handle := name + "-" + uuid.NewString()[:8]
		var id, account uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
		 FROM create_user_graph($1,$2,$3,'Witness',$3) g`, handle, handle+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	var host uuid.UUID
	f.admin, host = user("admin")
	f.member, _ = user("member")
	f.outsider, _ = user("outsider")
	f.stranger, _ = user("stranger")
	f.oowner, _ = user("orgowner")
	space := func(parent uuid.UUID, account *uuid.UUID, facts string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('space',$1,$2,'Witness space',NULL,NULL,$3)`,
			parent, "roles-"+uuid.NewString()[:12], f.admin).Scan(&id))
		_, err := tx.Exec(ctx, `INSERT INTO space(id,account_id) VALUES($1,$2)`, id, account)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, setRolesSpaceFacts, id, facts)
		require.NoError(t, err)
		return id
	}
	var platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	f.space = space(platform, &host, `{"parent_rights_policy":"closed","visibility":"active"}`)
	f.subspace = space(f.space, nil, `{"parent_rights_policy":"closed"}`)
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('room',$1,NULL,'Witness room',NULL,NULL,$2)`, f.subspace, f.admin).Scan(&f.room))
	_, err = tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,'updates')`, f.room)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'organization_id')::uuid,(g->>'account_id')::uuid
	 FROM create_organization($1,'Witness org',p_created_by=>$2,p_creator_roles=>false) g`, "org-"+uuid.NewString()[:12], f.oowner).Scan(&f.org, &f.orgAccount))
	for _, c := range []struct {
		actor, resource uuid.UUID
		role            string
	}{
		{f.admin, f.space, "member"}, {f.admin, f.space, "admin"}, {f.member, f.space, "member"}, {f.outsider, f.space, "member"},
		{f.oowner, f.org, "associate"}, {f.oowner, f.org, "owner"},
	} {
		_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,$2::text::authz_credential_role,$3,$1)`, c.actor, c.role, c.resource)
		require.NoError(t, err, c.role)
	}
	require.NoError(t, tx.Commit(ctx))
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	svc := &app.Services{
		Boot:            &app.BootService{Reader: &app.SubtreeService{Repository: store, Accounts: store}, Repository: store},
		Viewer:          &app.ViewerService{Reader: store},
		MembershipRoles: &app.MembershipRoleService{Tx: store, Candidates: store, Reader: store},
		Membership:      &app.MembershipService{Repository: store, Reader: store},
	}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives()}), true, false)
	return f
}

func (f *setRolesFixture) setRoles(t *testing.T, caller, resource, target uuid.UUID, roles ...string) setRolesResponse {
	t.Helper()
	if roles == nil {
		roles = []string{}
	}
	body, err := json.Marshal(map[string]any{"query": setRolesMutation, "variables": map[string]any{"resource": resource, "actor": target, "roles": roles}})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: caller, Effective: caller})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result setRolesResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func (f *setRolesFixture) roles(t *testing.T, actor, resource uuid.UUID) map[string]uuid.UUID {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT role::text,id FROM credential WHERE actor_id=$1 AND resource_id=$2`, actor, resource)
	require.NoError(t, err)
	out := map[string]uuid.UUID{}
	for rows.Next() {
		var role string
		var id uuid.UUID
		require.NoError(t, rows.Scan(&role, &id))
		out[role] = id
	}
	require.NoError(t, rows.Err())
	return out
}

func (f *setRolesFixture) reads(t *testing.T, actor, target uuid.UUID) bool {
	t.Helper()
	var allowed bool
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		for _, statement := range []string{fmt.Sprintf("SET LOCAL app.requester='%s'", actor), fmt.Sprintf("SET LOCAL app.actor='%s'", actor)} {
			if _, err := tx.Exec(t.Context(), statement); err != nil {
				return err
			}
		}
		return tx.QueryRow(t.Context(), `SELECT allowed FROM public.authz_evaluate(ARRAY[ROW($1,'READ')::public.authz_demand],false)`, target).Scan(&allowed)
	}))
	return allowed
}

func (f *setRolesFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, f.pool.QueryRow(t.Context(), query, args...).Scan(&n))
	return n
}

func requireCode(t *testing.T, response setRolesResponse, code string) {
	t.Helper()
	require.Len(t, response.Errors, 1, "%+v", response)
	require.Equal(t, code, response.Errors[0].Extensions.Code, response.Errors[0].Message)
}

func TestSetRolesTopLevelSpaceRefusesDirectMembership(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	requireCode(t, f.setRoles(t, f.admin, f.space, f.stranger, "member"), "FORBIDDEN")
	require.Empty(t, f.roles(t, f.stranger, f.space))
}

// A role's min_holders keeps its last holder (checked by setRoles, not a trigger): the organisation's
// only owner cannot drop the role.
func TestSetRolesKeepsTheRoleFloor(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	refusal := f.setRoles(t, f.oowner, f.org, f.oowner, "associate")
	requireCode(t, refusal, "ORGANIZATION_OWNER_REQUIRED")
	require.Equal(t, "owner", refusal.Errors[0].Extensions.Role)
	require.Equal(t, 1, refusal.Errors[0].Extensions.Limit)
	require.Equal(t, `the minimum for organization role "owner" is 1`, refusal.Errors[0].Message)
	require.Contains(t, f.roles(t, f.oowner, f.org), "owner")
}

// Formerly the authz_role_caps_validate trigger: declarations that count a role across its actor types must agree on its
// cap. Two such overlays of one space's lead that disagree leave no cap to admit by: adding a lead is invalid and grants
// nothing, while the type's own agreeing rows keep admitting it on another space.
func TestSetRolesRefusesARoleWhoseRoleScopedCapsDisagree(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		for _, statement := range []string{
			`CREATE TEMP TABLE overlay ON COMMIT DROP AS SELECT * FROM credential_allowed_role
			 WHERE resource_type='space' AND role::text='lead' AND resource_id IS NULL AND actor_type IN (ROW('exact','user')::authz_actor_selector,ROW('exact','virtual_contributor')::authz_actor_selector) AND parent_types IS NULL`,
			`UPDATE overlay SET resource_id='` + f.space.String() + `',count_scope='role',
			 max_holders=CASE WHEN (actor_type).entity_type='user' THEN 5 ELSE 7 END,min_holders=NULL`,
			`INSERT INTO credential_allowed_role SELECT * FROM overlay`} {
			if _, err := tx.Exec(t.Context(), statement); err != nil {
				return err
			}
		}
		return nil
	}))
	require.Empty(t, f.setRoles(t, f.admin, f.space, f.admin, "member", "admin").Errors)
	requireCode(t, f.setRoles(t, f.admin, f.space, f.member, "member", "lead"), "VALIDATION")
	require.NotContains(t, f.roles(t, f.member, f.space), "lead")
}

func TestSetRolesNonAdminIsRefusedAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	requireCode(t, f.setRoles(t, f.outsider, f.space, f.member, "member", "lead"), "FORBIDDEN")
	require.Len(t, f.roles(t, f.member, f.space), 1)
	require.Zero(t, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='set_roles'`))
}

func TestSetRolesSubspaceMembershipGivesRoomAccessAndTheMemberFact(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	require.False(t, f.reads(t, f.member, f.room))
	response := f.setRoles(t, f.admin, f.subspace, f.member, "member")
	require.Empty(t, response.Errors)
	require.Contains(t, f.roles(t, f.member, f.subspace), "member")
	require.True(t, f.reads(t, f.member, f.room))
	var payload struct {
		Origin      string               `json:"origin"`
		Roles       []string             `json:"roles"`
		Attribution map[string]uuid.UUID `json:"attribution"`
		ActorFacts  map[string]any       `json:"actor_facts"`
		RootSpaceID uuid.UUID            `json:"root_space_id"`
	}
	var raw []byte
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT payload FROM outbox WHERE kind='member.joined.v1' AND aggregate_id=$1`, f.subspace).Scan(&raw))
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.Equal(t, "direct", payload.Origin)
	require.Equal(t, []string{"member"}, payload.Roles)
	require.Equal(t, map[string]uuid.UUID{"effective": f.admin, "member": f.member}, payload.Attribution)
	require.Len(t, payload.ActorFacts, 2)
	require.Equal(t, f.space, payload.RootSpaceID)
}

func TestSetRolesRefusesUndeclaredRolesAndMissingEntryRole(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	requireCode(t, f.setRoles(t, f.admin, f.space, f.member, "member", "overlord"), "VALIDATION")
	requireCode(t, f.setRoles(t, f.admin, f.subspace, f.member, "lead"), "VALIDATION")
	requireCode(t, f.setRoles(t, f.admin, f.org, f.member, "member"), "VALIDATION")
	var platform uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT platform_id()`).Scan(&platform))
	requireCode(t, f.setRoles(t, f.admin, platform, f.member, "support"), "VALIDATION")
	require.Len(t, f.roles(t, f.member, f.space), 1)
	// A role declared only on other resource types is undeclared here; the declared role beside it is granted alone.
	requireCode(t, f.setRoles(t, f.admin, f.subspace, f.member, "member", "owner"), "VALIDATION")
	require.Empty(t, f.roles(t, f.member, f.subspace))
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member").Errors)
	require.Contains(t, f.roles(t, f.member, f.subspace), "member")
}

const directCandidatesQuery = `query Direct($resource: UUID!, $role: String!, $first: Int, $after: String, $actorType: String) {
 candidates(resource: $resource, role: $role, entry: DIRECT, first: $first, after: $after, actorType: $actorType) {
  edges { cursor node { id actorType url about { displayName description location facets { namespace name value } } ... on Agent { keywords } } }
  pageInfo { hasNextPage endCursor }
 }
}`

type directCandidatesResponse struct {
	Data *struct {
		Candidates struct {
			Edges []struct {
				Node struct {
					ID        uuid.UUID `json:"id"`
					ActorType string    `json:"actorType"`
				} `json:"node"`
			} `json:"edges"`
			PageInfo struct {
				HasNextPage bool    `json:"hasNextPage"`
				EndCursor   *string `json:"endCursor"`
			} `json:"pageInfo"`
		} `json:"candidates"`
	} `json:"data"`
	Errors []struct {
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

func (f *setRolesFixture) candidates(t *testing.T, caller, resource uuid.UUID, role string, first int, after, actorType *string) directCandidatesResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": directCandidatesQuery, "variables": map[string]any{
		"resource": resource, "role": role, "first": first, "after": after, "actorType": actorType,
	}})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: caller, Effective: caller})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result directCandidatesResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func (f *setRolesFixture) candidateIDs(t *testing.T, caller, resource uuid.UUID, role string) []uuid.UUID {
	t.Helper()
	ids := []uuid.UUID{}
	var after *string
	for {
		page := f.candidates(t, caller, resource, role, 1, after, nil)
		require.Empty(t, page.Errors)
		require.LessOrEqual(t, len(page.Data.Candidates.Edges), 1, "a page holds at most first candidates")
		for _, edge := range page.Data.Candidates.Edges {
			ids = append(ids, edge.Node.ID)
		}
		if !page.Data.Candidates.PageInfo.HasNextPage {
			return ids
		}
		after = page.Data.Candidates.PageInfo.EndCursor
	}
}

func TestDirectCandidatesListExactlyTheActorsSetRolesWouldAccept(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	members := f.candidateIDs(t, f.admin, f.subspace, "member")
	require.ElementsMatch(t, []uuid.UUID{f.admin, f.member, f.outsider}, members)
	require.NotContains(t, members, f.stranger)
	require.Empty(t, f.candidateIDs(t, f.admin, f.subspace, "lead"))
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member").Errors)
	require.ElementsMatch(t, []uuid.UUID{f.admin, f.outsider}, f.candidateIDs(t, f.admin, f.subspace, "member"))
	require.Equal(t, []uuid.UUID{f.member}, f.candidateIDs(t, f.admin, f.subspace, "lead"))
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member", "lead").Errors)
	require.Empty(t, f.candidateIDs(t, f.admin, f.subspace, "lead"))
}

// The role-set picker lists promoted virtual contributors first (legacy virtual.contributor.lookup.service.ts:205-208
// at 77fb57b60); every other candidate keeps its order, and a page of one crosses from the promoted to the unpromoted.
func TestDirectCandidatesListPromotedFirst(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	amy, zed := p248VirtualContributor(t, f.pool, f.orgAccount, f.admin, "zz amy"), p248VirtualContributor(t, f.pool, f.orgAccount, f.admin, "zz zed")
	f.grant(t, amy, f.space, "member")
	f.grant(t, zed, f.space, "member")
	before := f.candidateIDs(t, f.admin, f.subspace, "member")
	require.ElementsMatch(t, []uuid.UUID{f.admin, f.member, f.outsider, amy, zed}, before)
	require.Equal(t, zed, before[len(before)-1])
	p248Promote(t, f.pool, amy, false)
	p248Promote(t, f.pool, zed, true)
	require.Equal(t, append([]uuid.UUID{zed}, before[:len(before)-1]...), f.candidateIDs(t, f.admin, f.subspace, "member"))
}

func TestDirectCandidatesRefuseCallersWithoutTheGrantPrivilegeAndUndeclaredRoles(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	page := f.candidates(t, f.outsider, f.subspace, "member", 10, nil, nil)
	require.Len(t, page.Errors, 1)
	require.Equal(t, "FORBIDDEN", page.Errors[0].Extensions.Code)
	page = f.candidates(t, f.admin, f.subspace, "overlord", 10, nil, nil)
	require.Len(t, page.Errors, 1)
	require.Equal(t, "VALIDATION", page.Errors[0].Extensions.Code)
}

func (f *setRolesFixture) grant(t *testing.T, actor, resource uuid.UUID, roles ...string) {
	t.Helper()
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		for _, role := range roles {
			if _, err := tx.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,$2::text::authz_credential_role,$3,$1)`, actor, role, resource); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestSetRolesSubspaceAdminAndParentAdminAddAParentMemberAndOthersAreRefused(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	subAdmin, _ := f.user(t, "subadmin")
	f.grant(t, subAdmin, f.space, "member")
	f.grant(t, subAdmin, f.subspace, "member", "admin")
	requireCode(t, f.setRoles(t, f.member, f.subspace, f.outsider, "member"), "NOT_FOUND") // cannot read the private subspace
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member").Errors)
	requireCode(t, f.setRoles(t, f.member, f.subspace, f.outsider, "member"), "FORBIDDEN") // reads it, holds no GRANT
	require.Empty(t, f.setRoles(t, subAdmin, f.subspace, f.outsider, "member").Errors)
	require.Contains(t, f.roles(t, f.outsider, f.subspace), "member")
	require.Contains(t, f.roles(t, f.member, f.subspace), "member")
}

func (f *setRolesFixture) user(t *testing.T, name string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	var id, account uuid.UUID
	handle := name + "-" + uuid.NewString()[:8]
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
		 FROM create_user_graph($1,$2,$3,'Witness',$3) g`, handle, handle+"@example.test", name).Scan(&id, &account)
	}))
	return id, account
}

const leaveMutation = `mutation Leave($resource: UUID!) { leave(resource: $resource) { node { id } viewer { id } } }`

// leave is gated by SELF_LEAVE, which the seed grants to a space member on itself (as legacy): the
// member leaves, its member role is gone and the leave is audited; an actor holding no role there is refused and nothing is written.
func TestLeaveRemovesTheMembersOwnRoleAndRefusesANonMember(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	leave := func(actor uuid.UUID) setRolesResponse {
		body, err := json.Marshal(map[string]any{"query": leaveMutation, "variables": map[string]any{"resource": f.space}})
		require.NoError(t, err)
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result setRolesResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	require.Empty(t, f.roles(t, f.stranger, f.space))
	require.NotEmpty(t, leave(f.stranger).Errors)
	require.Zero(t, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave'`))
	require.Empty(t, leave(f.member).Errors)
	require.NotContains(t, f.roles(t, f.member, f.space), "member")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave'`))
}

func TestOrganizationDisassociatePreservesStewardsAndAccountRoles(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	ctx := t.Context()
	for _, grant := range []struct {
		resource uuid.UUID
		role     string
	}{{f.org, "admin"}, {f.orgAccount, "admin"}} {
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by)
		  VALUES($1,$2::text::authz_credential_role,$3,$1)`, f.oowner, grant.role, grant.resource)
		require.NoError(t, err)
	}
	roleIDs := f.roles(t, f.oowner, f.org)
	accountIDs := f.roles(t, f.oowner, f.orgAccount)
	leave := func(caller, resource uuid.UUID, actor *uuid.UUID, role string) setRolesResponse {
		body, err := json.Marshal(map[string]any{
			"query": `mutation Leave($resource: UUID!, $actor: UUID, $role: String) {
			  leave(resource: $resource, actor: $actor, role: $role) { viewer { id } }
			}`,
			"variables": map[string]any{"resource": resource, "actor": actor, "role": role},
		})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: caller, Effective: caller}), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result setRolesResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	require.NotEmpty(t, leave(f.stranger, f.org, &f.oowner, "associate").Errors)
	requireCode(t, leave(f.oowner, f.org, nil, "owner"), "ORGANIZATION_OWNER_REQUIRED")
	requireCode(t, leave(f.admin, f.space, nil, "associate"), "VALIDATION")
	require.Equal(t, roleIDs, f.roles(t, f.oowner, f.org))
	require.Empty(t, leave(f.oowner, f.org, nil, "associate").Errors)
	f.grant(t, f.member, f.org, "associate")
	require.Empty(t, leave(f.member, f.org, nil, "associate").Errors)
	require.Empty(t, f.roles(t, f.member, f.org))
	delete(roleIDs, "associate")
	require.Equal(t, roleIDs, f.roles(t, f.oowner, f.org))
	require.Equal(t, accountIDs, f.roles(t, f.oowner, f.orgAccount))
	requireCode(t, leave(f.oowner, f.org, nil, "owner"), "ORGANIZATION_OWNER_REQUIRED")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave' AND subject_id=$1
	  AND payload->'removed'='["associate"]'::jsonb AND jsonb_array_length(payload->'revoked')=1`, f.oowner))
}

func TestLeaveDeclaredRolesAndLastHolderFloors(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	ctx := t.Context()
	grant := func(actor, resource uuid.UUID, role string) {
		t.Helper()
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by)
		 VALUES($1,$2,$3::text::authz_credential_role,$1)`, actor, resource, role)
		require.NoError(t, err)
	}
	leave := func(caller, resource uuid.UUID, actor *uuid.UUID, role *string) setRolesResponse {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"query": `mutation Leave($resource:UUID!,$actor:UUID,$role:String) {
			 leave(resource:$resource,actor:$actor,role:$role){viewer{id}}
			}`,
			"variables": map[string]any{"resource": resource, "actor": actor, "role": role},
		})
		require.NoError(t, err)
		ctx := app.WithActor(ctx, app.ActorContext{Requester: caller, Effective: caller})
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result setRolesResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	admin, owner, invitee, platformRole := "admin", "owner", "invitee", "roles-admin"
	platform := entity.PlatformID
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&account))
	grant(f.admin, platform, platformRole)
	grant(f.member, f.space, invitee)
	requireCode(t, leave(f.admin, platform, nil, nil), "VALIDATION")
	requireCode(t, leave(f.admin, account, nil, nil), "VALIDATION")
	requireCode(t, leave(f.stranger, platform, &f.admin, &platformRole), "FORBIDDEN")
	requireCode(t, leave(f.admin, platform, nil, &platformRole), "VALIDATION")
	requireCode(t, leave(f.admin, account, nil, &owner), "VALIDATION")
	requireCode(t, leave(f.member, f.space, nil, &invitee), "VALIDATION")
	requireCode(t, leave(f.admin, f.space, nil, &admin), "VALIDATION")
	requireCode(t, leave(f.admin, f.space, nil, nil), "VALIDATION")
	for _, retained := range []struct {
		actor, resource uuid.UUID
		role            string
	}{
		{f.admin, platform, platformRole}, {f.admin, account, owner},
		{f.member, f.space, invitee}, {f.admin, f.space, admin}, {f.admin, f.space, "member"},
	} {
		require.Contains(t, f.roles(t, retained.actor, retained.resource), retained.role)
	}
	// Only the platform step-down refused by the holder minimum is recorded, alone (148-audit-authorising-role FR-003).
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave'`))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave' AND outcome='refused'
	 AND category='platform_role_assignment' AND subject_id=$1 AND initiator_id=$1`, f.admin))

	grant(f.stranger, f.space, admin)
	requireCode(t, leave(f.stranger, f.space, nil, nil), "FORBIDDEN")
	require.Empty(t, leave(f.stranger, f.space, nil, &admin).Errors)
	require.Empty(t, f.roles(t, f.stranger, f.space))
	grant(f.stranger, f.space, admin)
	grant(f.stranger, f.space, "member")
	_, err := f.pool.Exec(ctx, `UPDATE credential SET expires_at=now()-interval '1 hour' WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`, f.stranger, f.space)
	require.NoError(t, err)
	requireCode(t, leave(f.stranger, f.space, nil, nil), "FORBIDDEN")
	require.Empty(t, leave(f.admin, f.space, nil, nil).Errors)
	require.Empty(t, f.roles(t, f.admin, f.space))
	requireCode(t, leave(f.stranger, f.space, nil, &admin), "VALIDATION")
}

// Self-leave runs the role change's one removal path: leaving the space takes the member's subspace role with it,
// and the leave audit's receipt names both credentials, read from the deletes' own results.
func TestLeaveReceiptCountsWhatTheEntryRemovalTookBelow(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member").Errors)
	body, err := json.Marshal(map[string]any{"query": leaveMutation, "variables": map[string]any{"resource": f.space}})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.member, Effective: f.member})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result setRolesResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	require.Empty(t, result.Errors)
	require.Empty(t, f.roles(t, f.member, f.space))
	require.Empty(t, f.roles(t, f.member, f.subspace))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE category='space' AND action='leave' AND subject_id=$1
	 AND jsonb_array_length(payload->'revoked')=2`, f.member))
}

// Removal uses the declared revoke privilege. Assigning root membership remains
// a different privilege.
func TestSetRolesMemberRemovalUsesRevokeAuthority(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member").Errors)
	require.True(t, f.reads(t, f.member, f.room))
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member).Errors)
	require.Empty(t, f.roles(t, f.member, f.subspace))
	require.False(t, f.reads(t, f.member, f.room))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE category='space' AND action='set_roles' AND subject_id=$1
	 AND jsonb_array_length(payload->'revoked')=1`, f.member))
	requireCode(t, f.setRoles(t, f.member, f.space, f.member), "FORBIDDEN")
	require.Contains(t, f.roles(t, f.member, f.space), "member")
	require.Empty(t, f.setRoles(t, f.admin, f.space, f.member).Errors)
	require.Empty(t, f.roles(t, f.member, f.space))
}

// Removing an entry role takes the target's roles below the resource with it (the role change
// removes them, not a trigger), and the receipt counts them.
func TestSetRolesEntryRemovalTakesTheSubtreeWithIt(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member, "member").Errors)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var inner uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('space',$1,$2,'Inner space',NULL,NULL,$3)`,
		f.subspace, "inner-"+uuid.NewString()[:12], f.admin).Scan(&inner))
	_, err = tx.Exec(ctx, `INSERT INTO space(id) VALUES($1)`, inner)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, setRolesSpaceFacts, inner, `{"parent_rights_policy":"closed"}`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$3)`, f.member, inner, f.admin)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	require.Empty(t, f.setRoles(t, f.admin, f.subspace, f.member).Errors)
	require.Empty(t, f.roles(t, f.member, f.subspace))
	require.Empty(t, f.roles(t, f.member, inner))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE category='space' AND action='set_roles' AND subject_id=$1
	 AND jsonb_array_length(payload->'revoked')=2`, f.member))
}

// The client's community tab (client-web SpaceCommunityAdmin.v2.graphql: SpaceCommunityMembers, SpaceCommunityAdmin).
const communityQuery = `query Community($space: UUID!, $first: Int!) {
 members(resource: $space, first: $first) {
  edges { node { roles actor { id actorType url about { displayName facets { namespace name value } } ... on User { firstName email } } } }
  pageInfo { hasNextPage endCursor }
 }
 rolePolicies(resource: $space) { role actorType minHolders maxHolders holders }
}`

type communityResponse struct {
	Data *struct {
		Members struct {
			Edges []struct {
				Node struct {
					Roles []string `json:"roles"`
					Actor struct {
						ID    uuid.UUID `json:"id"`
						Email *string   `json:"email"`
						About struct {
							DisplayName string `json:"displayName"`
						} `json:"about"`
					} `json:"actor"`
				} `json:"node"`
			} `json:"edges"`
		} `json:"members"`
		RolePolicies []struct {
			Role       string `json:"role"`
			ActorType  string `json:"actorType"`
			MaxHolders *int   `json:"maxHolders"`
			Holders    int    `json:"holders"`
		} `json:"rolePolicies"`
	} `json:"data"`
	Errors []struct {
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

func (f *setRolesFixture) community(t *testing.T, caller, space uuid.UUID) communityResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": communityQuery, "variables": map[string]any{"space": space, "first": 50}})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: caller, Effective: caller})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result communityResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func TestCommunityRosterAndRolePoliciesServeTheClientsSelection(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	page := f.community(t, f.admin, f.space)
	require.Empty(t, page.Errors)
	roles := map[uuid.UUID][]string{}
	for _, edge := range page.Data.Members.Edges {
		roles[edge.Node.Actor.ID] = edge.Node.Roles
		require.NotEmpty(t, edge.Node.Actor.About.DisplayName)
	}
	require.ElementsMatch(t, []string{"admin", "member"}, roles[f.admin])
	require.Equal(t, []string{"member"}, roles[f.member])
	require.Contains(t, roles, f.outsider)
	require.NotContains(t, roles, f.stranger)
	// User.email is READ_USER_PII: the space admin reads every member's, a member only its own
	for _, edge := range page.Data.Members.Edges {
		require.NotNil(t, edge.Node.Actor.Email, "admin reads %s", edge.Node.Actor.ID)
	}
	for _, edge := range f.community(t, f.member, f.space).Data.Members.Edges {
		require.Equal(t, edge.Node.Actor.ID == f.member, edge.Node.Actor.Email != nil, "member reads %s", edge.Node.Actor.ID)
	}
	holders := map[string]int{}
	for _, policy := range page.Data.RolePolicies {
		if policy.ActorType == "user" {
			holders[policy.Role] = policy.Holders
			if policy.Role == "lead" {
				require.Equal(t, 2, *policy.MaxHolders)
			}
		}
	}
	require.Equal(t, 1, holders["admin"])
	require.Equal(t, 3, holders["member"])
	refused := f.community(t, f.stranger, f.space)
	require.NotEmpty(t, refused.Errors)
	// Room roles are declared for a messaging parent only; a content room under a space has none.
	room := f.community(t, f.admin, f.room)
	require.Empty(t, room.Errors)
	require.Empty(t, room.Data.RolePolicies)
}

// leave(resource, actor) removing another subject is authority over that subject, GRANT on it, as legacy's per-actor
// role-set policy (role.set.service.authorization.ts:213-280), never the requester's own SELF_LEAVE (BRIEF-act-as-v4):
// the organization owner removes the organization, the admin of a VC's hosting account removes that VC and not another
// account's VC; an associate, a plain member removing another member and a stranger are refused and nothing changes.
func TestLeaveRemovesAnotherSubjectOnlyUnderGrantOnIt(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	ctx := t.Context()
	user := func(name string) (uuid.UUID, uuid.UUID) {
		handle := name + "-" + uuid.NewString()[:8]
		var id, account uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM create_user_graph($1,$2,$3,'Witness',$3) g`,
			handle, handle+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	vc := func(account, creator uuid.UUID) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Witness VC','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`,
			account, creator).Scan(&id))
		return id
	}
	associate, _ := user("associate")
	keeper, keeperAccount := user("keeper")
	other, otherAccount := user("other")
	mine, theirs := vc(keeperAccount, keeper), vc(otherAccount, other)
	for _, c := range []struct {
		actor, resource uuid.UUID
		role            string
	}{{associate, f.org, "associate"}, {f.org, f.space, "member"}, {mine, f.space, "member"}, {theirs, f.space, "member"},
		{keeper, keeperAccount, "admin"}, {other, otherAccount, "admin"}} {
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,$2::text::authz_credential_role,$3,$1)
		 ON CONFLICT DO NOTHING`, c.actor, c.role, c.resource)
		require.NoError(t, err, c.role)
	}
	leave := func(caller, subject uuid.UUID) setRolesResponse {
		body, err := json.Marshal(map[string]any{"query": `mutation Leave($resource: UUID!, $actor: UUID) { leave(resource: $resource, actor: $actor) { viewer { id } } }`,
			"variables": map[string]any{"resource": f.space, "actor": subject}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: caller, Effective: caller}), http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
		var result setRolesResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	for _, refused := range []struct {
		caller, subject uuid.UUID
		code            string // a subject the caller cannot see stays hidden
	}{
		{associate, f.org, "FORBIDDEN"}, {f.stranger, f.org, "FORBIDDEN"}, {f.member, f.outsider, "FORBIDDEN"},
		{keeper, theirs, "NOT_FOUND"}, {f.admin, mine, "NOT_FOUND"},
	} {
		requireCode(t, leave(refused.caller, refused.subject), refused.code)
		require.Contains(t, f.roles(t, refused.subject, f.space), "member")
	}
	requireCode(t, leave(f.stranger, uuid.New()), "NOT_FOUND") // an unknown subject is refused before any membership read
	require.Zero(t, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave'`))
	for _, allowed := range []struct{ caller, subject uuid.UUID }{{f.oowner, f.org}, {keeper, mine}} {
		require.Empty(t, leave(allowed.caller, allowed.subject).Errors)
		require.NotContains(t, f.roles(t, allowed.subject, f.space), "member")
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='leave' AND subject_id=$1 AND initiator_id=$2
		 AND effective_actor_id=$2`, allowed.subject, allowed.caller))
	}
	require.Contains(t, f.roles(t, theirs, f.space), "member")
}
