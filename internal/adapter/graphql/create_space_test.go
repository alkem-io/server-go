package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/bootstrap"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const createSpaceMutation = `mutation CreateSpace($input: CreateSpaceInput!) { createSpace(input: $input) {
  node { id ... on Space { url handle depth about { displayName tagline description } tags can { createSubspace } } }
  omissions { path code } } }`

// createSpaceFixture is the bootstrapped platform (eco1, its host organisation, the slot templates and space plans) with an
// organisation whose admin may create on its account under an account plan of one free and one plus space, a member of
// eco1, an admin of eco1 who is not a member, and a user with no grant.
type createSpaceFixture struct {
	pool                               *pgxpool.Pool
	handler                            http.Handler
	eco1, org, account                 uuid.UUID
	admin, member, eco1Admin, outsider uuid.UUID
	freePlan, plusPlan                 uuid.UUID
	treePost                           uuid.UUID
}

func newCreateSpaceFixture(t *testing.T) *createSpaceFixture {
	t.Helper()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.NoError(t, bootstrap.Run(ctx, store,
		config.Bootstrap{DefaultFlowStates: []string{"Backlog", "Done"}}, core, zaptest.NewLogger(t)))
	f := &createSpaceFixture{pool: pool}
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='space' AND handle='eco1'`).Scan(&f.eco1))
	// eco1 lets its members create subspaces (grant rule 89's allow_subspaces condition)
	_, err = pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar WHERE entity_id=$1 AND fact_id='allow_subspaces'`, f.eco1)
	require.NoError(t, err)
	user := func() (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Create','Space','Create space')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&id))
		return id
	}
	f.admin, f.member, f.eco1Admin, f.outsider = user(), user(), user(), user()
	creation := app.Creation{Repo: store}
	handle := "cs-org-" + uuid.NewString()[:8]
	bound := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	f.org, f.account, err = creation.CreateOrganization(bound, entity.PlatformID, core, &handle, app.CreationProfile{Name: "Creating organisation"})
	require.NoError(t, err)
	for _, grant := range []struct {
		actor, resource uuid.UUID
		role            string
	}{{f.admin, f.org, "admin"}, {f.member, f.eco1, "member"}, {f.eco1Admin, f.eco1, "admin"}} {
		// the organisation's admin, as the bootstrap makes its host's: AssignRole gives them its account's admin
		require.NoError(t, creation.AssignRole(bound, core, grant.actor, grant.resource, credential.Role(grant.role)))
	}
	f.planned(t, f.account, 1, 1)
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM license_plan WHERE name='SPACE_LICENSE_FREE'`).Scan(&f.freePlan))
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM license_plan WHERE name='SPACE_LICENSE_PLUS'`).Scan(&f.plusPlan))
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store},
			SpaceCreate: &creation, SpaceWrites: &app.SpaceWriteService{Tx: store}}}}), true, false)
	return f
}

// planned gives an account an account plan of free and plus space quantities, under the plan fence.
func (f *createSpaceFixture) planned(t *testing.T, account uuid.UUID, free, plus int) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var plan uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO license_plan(name,scope) VALUES($1,'account') RETURNING id`, "cs-"+uuid.NewString()).Scan(&plan))
	_, err = tx.Exec(ctx, `INSERT INTO plan_entitlement(plan_id,entitlement,quantity) VALUES($1,'account-space-free',$2),($1,'account-space-plus',$3)`, plan, free, plus)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, plan, account)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

type createSpaceResult struct {
	Data struct {
		CreateSpace *struct {
			Node struct {
				ID     uuid.UUID
				URL    string
				Handle string
				Depth  int
				About  struct{ DisplayName, Tagline, Description *string }
				Tags   []string
				Can    struct{ CreateSubspace bool }
			}
			Omissions []struct{ Path, Code string }
		}
	}
	Errors []struct {
		Message    string
		Extensions struct{ Code, Slot string }
	}
}

func (f *createSpaceFixture) create(t *testing.T, actor uuid.UUID, input map[string]any) createSpaceResult {
	t.Helper()
	context := app.ActorContext{Anonymous: true}
	if actor != uuid.Nil {
		context = app.ActorContext{Requester: actor, Effective: actor}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), context)))
	}))
	defer server.Close()
	body, err := json.Marshal(map[string]any{"query": createSpaceMutation, "variables": map[string]any{"input": input}})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	var result createSpaceResult
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	return result
}

func (f *createSpaceFixture) refused(t *testing.T, actor uuid.UUID, input map[string]any, code string) createSpaceResult {
	t.Helper()
	before := f.rows(t)
	result := f.create(t, actor, input)
	require.Nil(t, result.Data.CreateSpace)
	require.Len(t, result.Errors, 1, "%+v", result.Errors)
	require.Equal(t, code, result.Errors[0].Extensions.Code, result.Errors[0].Message)
	require.Equal(t, before, f.rows(t), "a refusal writes nothing")
	return result
}

// rows counts every table a creation writes.
func (f *createSpaceFixture) rows(t *testing.T) (counts [8]int) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM entity),(SELECT count(*) FROM space),
 (SELECT count(*) FROM credential),(SELECT count(*) FROM plan_assignment),(SELECT count(*) FROM label),(SELECT count(*) FROM link),
 (SELECT count(*) FROM entity_reference),(SELECT count(*) FROM outbox)`).Scan(&counts[0], &counts[1], &counts[2], &counts[3],
		&counts[4], &counts[5], &counts[6], &counts[7]))
	return counts
}

func blueprint(name string, extra map[string]any) map[string]any {
	envelope := map[string]any{"v": 1, "root": "s", "nodes": []any{map[string]any{"key": "s", "parent": nil, "type": "space",
		"profile": map[string]any{"display_name": name, "tagline": "Created tagline", "description": "Created description"}}}}
	for key, value := range extra {
		envelope[key] = value
	}
	return envelope
}

func (f *createSpaceFixture) roles(t *testing.T, actor, resource uuid.UUID) (roles []string) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(role::text ORDER BY role::text),'{}') FROM credential
 WHERE actor_id=$1 AND resource_id=$2`, actor, resource).Scan(&roles))
	return roles
}

func (f *createSpaceFixture) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), query, args...).Scan(&n))
	return n
}

func TestCreateSpaceTopLevelOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	account := f.account.String()
	handle := "cs-top-" + uuid.NewString()[:8]
	t.Run("refusals", func(t *testing.T) {
		f.refused(t, uuid.Nil, map[string]any{"account": account, "blueprint": blueprint("Anonymous", nil)}, "FORBIDDEN")
		f.refused(t, f.outsider, map[string]any{"account": account, "blueprint": blueprint("Outsider", nil)}, "FORBIDDEN")
		f.refused(t, f.admin, map[string]any{"account": account, "parent": f.eco1.String(), "blueprint": blueprint("Both", nil)}, "VALIDATION")
		f.refused(t, f.admin, map[string]any{"blueprint": blueprint("Neither", nil)}, "VALIDATION")
		f.refused(t, f.admin, map[string]any{"account": account, "blueprint": blueprint("No", nil)}, "VALIDATION")
		f.refused(t, f.admin, map[string]any{"account": account, "handle": "bad handle!", "blueprint": blueprint("Bad handle", nil)}, "VALIDATION")
		f.refused(t, f.admin, map[string]any{"account": account, "plan": uuid.NewString(), "blueprint": blueprint("Foreign plan", nil)}, "VALIDATION")
		f.refused(t, f.admin, map[string]any{"account": account, "template": uuid.NewString(), "blueprint": blueprint("Unknown template", nil)}, "NOT_FOUND")
		// an unknown account or parent, or one of another type, before the gate (legacy getAccountOrFail, getSpaceOrFail)
		f.refused(t, f.admin, map[string]any{"account": uuid.NewString(), "blueprint": blueprint("Unknown account", nil)}, "NOT_FOUND")
		f.refused(t, f.admin, map[string]any{"account": f.eco1.String(), "blueprint": blueprint("A space as account", nil)}, "NOT_FOUND")
		f.refused(t, f.admin, map[string]any{"parent": uuid.NewString(), "blueprint": blueprint("Unknown parent", nil)}, "NOT_FOUND")
		f.refused(t, f.admin, map[string]any{"account": account, "blueprint": blueprint("Upload", map[string]any{"files": []any{map[string]any{"owner": "s"}}})}, "UNAVAILABLE")
		differing := blueprint("Settings", nil)
		differing["nodes"].([]any)[0].(map[string]any)["data"] = map[string]any{"settings": map[string]any{"privacy": "differs"}}
		f.refused(t, f.admin, map[string]any{"account": account, "blueprint": differing}, "VALIDATION")
	})
	t.Run("the organisation admin administers its account through AssignRole alone", func(t *testing.T) {
		core, err := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy()).ServiceActor(t.Context(), "core")
		require.NoError(t, err)
		require.Equal(t, []string{"admin"}, f.roles(t, f.admin, f.account))
		require.NoError(t, app.Creation{Repo: postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())}.AssignRole(
			app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), core, f.admin, f.org, "owner"))
		require.Equal(t, []string{"admin"}, f.roles(t, f.admin, f.account), "becoming its owner too adds no second grant")
	})
	t.Run("first create takes the free plan, with the roles and tags", func(t *testing.T) {
		long := string(bytes.Repeat([]byte("t"), 129)) // no API tag cap
		result := f.create(t, f.admin, map[string]any{"account": account, "handle": handle, "blueprint": blueprint("Top space",
			map[string]any{"labels": []any{map[string]any{"owner": "s", "type": "core.tags", "name": "tags", "value_text": "climate", "sort_order": 0},
				map[string]any{"owner": "s", "type": "core.tags", "name": "tags", "value_text": long, "sort_order": 1}}})})
		require.Empty(t, result.Errors)
		node := result.Data.CreateSpace.Node
		require.Equal(t, handle, node.Handle)
		require.Equal(t, "/"+handle, node.URL)
		require.Equal(t, "Created description", *node.About.Description)
		require.ElementsMatch(t, []string{"climate", long}, node.Tags)
		require.Empty(t, result.Data.CreateSpace.Omissions)
		require.Equal(t, []string{"admin", "lead", "member"}, f.roles(t, f.admin, node.ID))
		require.Equal(t, []string{"lead", "member"}, f.roles(t, f.org, node.ID), "the hosting organisation, as legacy")
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM plan_assignment WHERE target_entity_id=$1 AND plan_id=$2`, node.ID, f.freePlan))
	})
	t.Run("a taken handle is refused under its own code", func(t *testing.T) {
		taken := f.refused(t, f.admin, map[string]any{"account": account, "handle": handle, "blueprint": blueprint("Again", nil)}, "HANDLE_TAKEN")
		require.Equal(t, "handle is taken", taken.Errors[0].Message)
	})
	t.Run("free exhausted, the omitted plan takes plus; an explicit exhausted free never switches", func(t *testing.T) {
		f.refused(t, f.admin, map[string]any{"account": account, "plan": f.freePlan.String(), "blueprint": blueprint("Free again", nil)}, "ENTITLEMENT")
		result := f.create(t, f.admin, map[string]any{"account": account, "blueprint": blueprint("Plus space", nil)})
		require.Empty(t, result.Errors)
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM plan_assignment WHERE target_entity_id=$1 AND plan_id=$2`,
			result.Data.CreateSpace.Node.ID, f.plusPlan))
		f.refused(t, f.admin, map[string]any{"account": account, "blueprint": blueprint("Exhausted", nil)}, "ENTITLEMENT")
	})
}

func TestCreateSubspaceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	parent := f.eco1.String()
	floor := f.count(t, `SELECT CASE WHEN count(*)=0 THEN 0 ELSE LEAST(min(s.sort_order),0)-1 END FROM space s JOIN entity e ON e.id=s.id
 WHERE e.parent_id=$1`, f.eco1)
	first := f.create(t, f.member, map[string]any{"parent": parent, "blueprint": blueprint("Member child", nil)})
	require.Empty(t, first.Errors)
	child := first.Data.CreateSpace.Node
	require.Equal(t, 1, child.Depth)
	var sidebar []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT c.settings->'sidebar' FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order,c.id LIMIT 1)`, child.ID).Scan(&sidebar))
	require.Equal(t, []string{"intent", "about", "createPost", "community", "events", "activity", "index", "subspaceLinks", "virtualContributors", "updates"}, sidebar)
	require.Equal(t, []string{"admin", "lead", "member"}, f.roles(t, f.member, child.ID), "a member of the parent")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM outbox WHERE kind='activity.subspace.created.v1' AND aggregate_id=$1`, child.ID))
	second := f.create(t, f.eco1Admin, map[string]any{"parent": parent, "blueprint": blueprint("Admin child", nil)})
	require.Empty(t, second.Errors)
	require.Empty(t, f.roles(t, f.eco1Admin, second.Data.CreateSpace.Node.ID), "a holder who is not a member of the parent")
	var orders [2]int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT sort_order FROM space WHERE id=$1),(SELECT sort_order FROM space WHERE id=$2)`,
		child.ID, second.Data.CreateSpace.Node.ID).Scan(&orders[0], &orders[1]))
	require.Equal(t, [2]int{floor, min(floor, 0) - 1}, orders, "a new child goes first (legacy space.service.ts:1704-1710)")
	f.refused(t, f.outsider, map[string]any{"parent": parent, "blueprint": blueprint("Outsider child", nil)}, "FORBIDDEN")
	// under an empty parent the first child is 0; in a custom-sorted parent (3, -2) the new child is -3, listed first
	inner := child.ID.String()
	var siblings [3]uuid.UUID
	for i := range siblings {
		result := f.create(t, f.member, map[string]any{"parent": inner, "blueprint": blueprint(fmt.Sprintf("Sorted %d", i), nil)})
		require.Empty(t, result.Errors)
		siblings[i] = result.Data.CreateSpace.Node.ID
		if i == 0 {
			require.Equal(t, 0, f.count(t, `SELECT sort_order FROM space WHERE id=$1`, siblings[0]))
			_, err := f.pool.Exec(t.Context(), `UPDATE space SET sort_order=3 WHERE id=$1`, siblings[0])
			require.NoError(t, err)
		}
		if i == 1 {
			_, err := f.pool.Exec(t.Context(), `UPDATE space SET sort_order=-2 WHERE id=$1`, siblings[1])
			require.NoError(t, err)
		}
	}
	require.Equal(t, -3, f.count(t, `SELECT sort_order FROM space WHERE id=$1`, siblings[2]))
}

func TestCreateSubspaceHandleLengthOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	const count = `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='space'`
	before := f.count(t, count, f.eco1)
	in := map[string]any{"parent": f.eco1, "blueprint": blueprint("Subspace handle limit", nil)}
	for _, handle := range []string{"dd", strings.Repeat("a", 29)} {
		in["handle"] = handle
		f.refused(t, f.member, in, "VALIDATION")
		require.Equal(t, before, f.count(t, count, f.eco1))
	}
	for _, handle := range []string{"ddd", strings.Repeat("b", 28)} {
		in["handle"] = handle
		created := f.create(t, f.member, in)
		require.Empty(t, created.Errors)
		require.Equal(t, handle, created.Data.CreateSpace.Node.Handle)
	}
	// in["handle"] is now a sibling's handle
	taken := f.refused(t, f.member, in, "HANDLE_TAKEN")
	require.Equal(t, "handle is taken", taken.Errors[0].Message)
}

func TestCreateSubspaceUsesDefaultSidebarWhenTemplateOmitsIt(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	template, _ := f.templateTree(t)
	_, err := f.pool.Exec(t.Context(), `UPDATE template SET settings='{"level":1}' WHERE id=$1`, template)
	require.NoError(t, err)
	create := func(name string, source *uuid.UUID) (firstPhase []string) {
		t.Helper()
		input := map[string]any{"parent": f.eco1, "blueprint": blueprint(name, nil)}
		if source != nil {
			input["template"] = source
		}
		result := f.create(t, f.member, input)
		require.Empty(t, result.Errors)
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT c.settings->'sidebar' FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order,c.id LIMIT 1)`, result.Data.CreateSpace.Node.ID).Scan(&firstPhase))
		return firstPhase
	}
	require.Contains(t, create("From the platform default", nil), "about")
	generic := []string{"intent", "createPost", "applicationButton", "search", "index"}
	require.Equal(t, generic, create("From an unconfigured template", &template))
	for _, variant := range []struct {
		name, settings string
		want           []string
	}{
		{"With the sidebar disabled", `{"sidebar":[]}`, []string{}},
		{"With a custom sidebar", `{"sidebar":["about","community"]}`, []string{"about", "community"}},
		{"With a null sidebar", `{"sidebar":null}`, generic},
	} {
		_, err := f.pool.Exec(t.Context(), `UPDATE choice c SET settings=$2::jsonb FROM choice_set cs,entity e
 WHERE c.choice_set_id=cs.id AND cs.owner_entity_id=e.id AND e.parent_id=$1 AND e.entity_type='space'`, template, variant.settings)
		require.NoError(t, err)
		require.Equal(t, variant.want, create(variant.name, &template))
	}
	_, err = f.pool.Exec(t.Context(), `UPDATE space s SET settings=settings||'{"subspace_sidebar":["events"]}'
 FROM entity e WHERE e.id=s.id AND e.parent_id=$1`, template)
	require.NoError(t, err)
	require.Equal(t, generic, create("With a template-wide sidebar left over", &template))
}

// The parent type's max_children row, counting every child entity, decides whether a child is created, with no code or
// rule edit.
func TestCreateSubspaceFollowsTheMaxChildrenRowOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	first := f.create(t, f.eco1Admin, map[string]any{"parent": f.eco1.String(), "blueprint": blueprint("Bounded parent", nil)})
	require.Empty(t, first.Errors)
	parent := first.Data.CreateSpace.Node.ID.String()
	children := f.count(t, `SELECT count(*) FROM entity WHERE parent_id=$1`, first.Data.CreateSpace.Node.ID)
	setChildren := func(value any) {
		_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_config SET max_children=$1 WHERE entity_type='space'`, value)
		require.NoError(t, err)
	}
	setChildren(children + 1) // room for one subspace
	require.Empty(t, f.create(t, f.eco1Admin, map[string]any{"parent": parent, "blueprint": blueprint("Only child", nil)}).Errors)
	f.refused(t, f.eco1Admin, map[string]any{"parent": parent, "blueprint": blueprint("Second child", nil)}, "VALIDATION")
	setChildren(nil)
	require.Empty(t, f.create(t, f.eco1Admin, map[string]any{"parent": parent, "blueprint": blueprint("Second child", nil)}).Errors)
}

// The ('space','space') max_depth row decides both the flag and the write, with no code or rule edit.
func TestCreateSubspaceFollowsTheMaxDepthRowOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	chain := []uuid.UUID{f.eco1}
	for depth := 1; depth <= 4; depth++ {
		setDepth := func(value any) {
			_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_allowed_hierarchy SET max_depth=$1 WHERE parent_type='space' AND child_type='space'`, value)
			require.NoError(t, err)
		}
		for _, limit := range []any{2, 4, nil} {
			setDepth(limit)
			admitted := limit == nil || depth <= limit.(int)
			result := f.create(t, f.eco1Admin, map[string]any{"parent": chain[len(chain)-1].String(), "blueprint": blueprint(fmt.Sprintf("Depth %d", depth), nil)})
			if !admitted {
				require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code, "depth %d under %v", depth, limit)
				continue
			}
			require.Empty(t, result.Errors, "depth %d under %v", depth, limit)
			node := result.Data.CreateSpace.Node
			require.Equal(t, depth, node.Depth)
			require.Equal(t, limit == nil || depth < limit.(int), node.Can.CreateSubspace, "flag at depth %d under %v", depth, limit)
			if limit == nil {
				chain = append(chain, node.ID)
			}
		}
	}
}

// templateTree is a template under eco1 whose body has children A (holding A1) and B, each with its stage set, and a
// reference the creator may not READ (a private space of another account).
func (f *createSpaceFixture) templateTree(t *testing.T) (template, a1 uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO template(id,kind) VALUES(create_entity_with_profile('template',$1,NULL,'Tree template',p_created_by=>$2),'space')
 RETURNING id`, f.eco1, f.admin).Scan(&template))
	facts := `{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}`
	space := func(parent uuid.UUID, name string, order int) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,$4,NULL,$5)`, parent, "tree-"+uuid.NewString()[:8], name, facts, f.admin).Scan(&id))
		_, err := tx.Exec(ctx, `UPDATE space SET sort_order=$2 WHERE id=$1`, id, order)
		require.NoError(t, err)
		var set uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT $1,a.id,COALESCE(a.options->>'instance_name','default'),cs.settings FROM attribute_type a
 JOIN choice_set cs ON cs.attribute_type_id=a.id AND cs.owner_entity_id=$2 WHERE a.namespace='core' AND a.name='stage' RETURNING id`, id, f.eco1).Scan(&set))
		_, err = tx.Exec(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by) VALUES($1,'Backlog',0,$2)`, set, f.admin)
		require.NoError(t, err)
		return id
	}
	body := space(template, "Tree body", 0)
	// a post ranked before the child spaces: the canonical keys are n1 body, n2 the post, n3 A, n4 A1, n5 B
	var post uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO post(id,stage_id,content_kind,sort_order,settings,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,'Tree post',NULL,NULL,$2),c.id,'text',-1,'{}','{}' FROM choice c
 JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1 RETURNING id`, body, f.admin).Scan(&post))
	a := space(body, "Child A", 0)
	a1 = space(a, "Grandchild A1", 0)
	b := space(body, "Child B", 1)
	f.treePost = post
	_, err = tx.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'item')`, post, b)
	require.NoError(t, err)
	var stranger, strangerAccount, private uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM (SELECT create_user_graph(NULL,$1,'Tree','Stranger','Tree stranger') g) x`,
		uuid.NewString()+"@example.test").Scan(&stranger, &strangerAccount))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Private elsewhere','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$2,$3)`,
		"tree-private-"+uuid.NewString()[:8], strangerAccount, stranger).Scan(&private))
	// on the body: an unreadable external target, and a readable one its role does not admit (trusted_org names organisations)
	_, err = tx.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'item'),($1,$3,'trusted_org')`, body, private, f.eco1)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return template, a1
}

func TestCreateSpaceFromTemplateTreeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	core, err := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy()).ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	require.NoError(t, app.Creation{Repo: postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())}.AssignRole(
		app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), core, f.admin, f.eco1, "member"))
	template, a1 := f.templateTree(t)
	f.planned(t, f.account, 2, 0)
	spaces := func(root uuid.UUID) int {
		return f.count(t, `WITH RECURSIVE d AS (SELECT $1::uuid AS id UNION ALL SELECT e.id FROM entity e JOIN d ON e.parent_id=d.id
 WHERE e.parent_id<>e.id AND e.entity_type='space') SELECT count(*) FROM d`, root)
	}
	top := f.create(t, f.admin, map[string]any{"account": f.account.String(), "template": template.String(), "blueprint": blueprint("From the tree", nil)})
	require.Empty(t, top.Errors)
	require.Equal(t, 4, spaces(top.Data.CreateSpace.Node.ID), "the body, A, A1 and B")
	unavailable := make([]struct{ Path, Code string }, 0, 3)
	unavailable = append(unavailable, struct{ Path, Code string }{"n1/references/0", "REFERENCE_UNAVAILABLE"},
		struct{ Path, Code string }{"n1/references/1", "REFERENCE_UNAVAILABLE"})
	require.Equal(t, unavailable, top.Data.CreateSpace.Omissions, "unreadable, then not of the role's target type")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_reference r JOIN entity p ON p.id=r.owner_entity_id
 JOIN profile pp ON pp.entity_id=p.id JOIN entity b ON b.id=r.target_entity_id JOIN profile bp ON bp.entity_id=b.id
 WHERE p.parent_id=$1 AND pp.display_name='Tree post' AND bp.display_name='Child B' AND b.parent_id=$1`,
		top.Data.CreateSpace.Node.ID), "the post's local reference points at the copied B")
	for child, want := range map[string][]string{ // Child A also holds the inviter of its admin's subspace A1
		"Child A": {"admin", "inviter", "lead", "member"}, "Grandchild A1": {"admin", "lead", "member"}, "Child B": {"admin", "lead", "member"},
	} {
		require.Equal(t, want, f.roles(t, f.admin, uuid.MustParse(f.idByName(t, child, top.Data.CreateSpace.Node.ID))),
			"a top-level create gives the creator roles on every copied child")
	}
	// A1 now holds a pending document: the template is not ready,
	// then ready; the L1 create skips A1 at the depth limit
	var memo uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'A1 memo',NULL,NULL,$2,'richtext'),'richtext','standalone' RETURNING id`, a1, f.admin).Scan(&memo))
	f.refused(t, f.admin, map[string]any{"account": f.account.String(), "template": template.String(), "blueprint": blueprint("Pending", nil)}, "TEMPLATE_NOT_READY")
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET content_version=1 WHERE id=$1`, memo)
	require.NoError(t, err)
	sub := f.create(t, f.admin, map[string]any{"parent": f.eco1.String(), "template": template.String(), "blueprint": blueprint("Tree subspace", nil)})
	require.Empty(t, sub.Errors)
	require.Equal(t, 3, spaces(sub.Data.CreateSpace.Node.ID), "the body, A and B; A1 is past the max_depth")
	require.Equal(t, append(unavailable, struct{ Path, Code string }{"n4", "DEPTH_EXCEEDED"}),
		sub.Data.CreateSpace.Omissions, "n4 is A1's canonical key (the post ranks before A), never its handle; source order")
	require.Equal(t, []string{"admin", "lead", "member"}, f.roles(t, f.admin, sub.Data.CreateSpace.Node.ID), "a member of the parent")
	require.Empty(t, f.roles(t, f.admin, uuid.MustParse(f.idByName(t, "Child A", sub.Data.CreateSpace.Node.ID))),
		"a subspace's copied children take no creator roles (legacy space.service.ts:1697, 1726-1744)")
	// a local reference to the skipped A1 dangles: the whole create refuses
	_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'item')`, f.treePost, a1)
	require.NoError(t, err)
	f.refused(t, f.admin, map[string]any{"parent": f.eco1.String(), "template": template.String(), "blueprint": blueprint("Dangling", nil)}, "VALIDATION")
	// B, copied at L1, now holds a pending document too: the template's readiness is told before the dangling reference
	_, err = f.pool.Exec(t.Context(), `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'B memo',NULL,NULL,$2,'richtext'),'richtext','standalone'`,
		f.idByName(t, "Child B", template), f.admin)
	require.NoError(t, err)
	f.refused(t, f.admin, map[string]any{"parent": f.eco1.String(), "template": template.String(), "blueprint": blueprint("Dangling and pending", nil)}, "TEMPLATE_NOT_READY")
	var classification, bodiless uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM template WHERE kind='classification' LIMIT 1`).Scan(&classification))
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,NULL,'Bodiless',p_created_by=>$2),'space' RETURNING id`, f.eco1, f.admin).Scan(&bodiless))
	f.refused(t, f.admin, map[string]any{"parent": f.eco1.String(), "template": classification.String(), "blueprint": blueprint("Classification", nil)}, "VALIDATION")
	f.refused(t, f.admin, map[string]any{"parent": f.eco1.String(), "template": bodiless.String(), "blueprint": blueprint("Bodiless", nil)}, "TEMPLATE_NOT_READY")
	f.refused(t, f.outsider, map[string]any{"account": f.account.String(), "template": template.String(), "blueprint": blueprint("No READ", nil)}, "FORBIDDEN")
}

func (f *createSpaceFixture) idByName(t *testing.T, name string, root uuid.UUID) (id string) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH RECURSIVE d AS (SELECT $1::uuid AS id UNION ALL SELECT e.id FROM entity e JOIN d ON e.parent_id=d.id
 WHERE e.parent_id<>e.id AND e.entity_type='space') SELECT d.id::text FROM d JOIN profile p ON p.entity_id=d.id WHERE p.display_name=$2`, root, name).Scan(&id))
	return id
}

// A subspace's default template: the root space's subspace_default, else the platform's subspace, and none refuses
// (clearing a slot deletes its row).
func TestCreateSubspaceDefaultTemplateInheritanceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	core, err := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy()).ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	require.NoError(t, app.Creation{Repo: postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())}.AssignRole(
		app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), core, f.admin, f.eco1, "member"))
	template, _ := f.templateTree(t)
	bind := func(statement string, args ...any) {
		_, err := f.pool.Exec(t.Context(), statement, args...)
		require.NoError(t, err)
	}
	origin := func(result createSpaceResult) (id uuid.UUID) {
		require.Empty(t, result.Errors)
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT origin_template_id FROM space WHERE id=$1`, result.Data.CreateSpace.Node.ID).Scan(&id))
		return id
	}
	var platformSubspace uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT template_id FROM template_default WHERE slot='subspace' AND owner_entity_id=platform_id()`).Scan(&platformSubspace))
	input := map[string]any{"parent": f.eco1.String(), "blueprint": blueprint("Default child", nil)}
	require.Equal(t, platformSubspace, origin(f.create(t, f.admin, input)), "no root override: the platform's subspace slot")
	bind(`UPDATE template SET settings='{"level":1}' WHERE id=$1`, template) // the subspace slots' level (template_slot.level)
	bind(`INSERT INTO template_default(owner_entity_id,slot,template_id) SELECT $1,'subspace_default',$2`, f.eco1, template)
	// with no `template` (nothing held: the picker cleared with Clear, or nothing preselected) the root's binding is copied
	require.Equal(t, template, origin(f.create(t, f.admin, input)), "the root space's subspace_default")
	// the dialog submits the root default it previewed (A, the tree template), as legacy (useCreateSubspace.ts:348-356):
	// rebound to B (the platform's subspace) after the preview, the create still copies A
	rebind := `UPDATE template_default d SET template_id=$2 WHERE d.owner_entity_id=$1 AND d.slot='subspace_default'`
	bind(rebind, f.eco1, platformSubspace)
	previewed := map[string]any{"parent": f.eco1.String(), "template": template.String(), "blueprint": blueprint("Previewed child", nil)}
	require.Equal(t, template, origin(f.create(t, f.admin, previewed)), "the previewed A, not the rebound B")
	// B, the platform's subspace, is a root default this caller cannot READ (grant rule 182): the dialog's defaults read
	// masks it (the slot with no template), so nothing is preselected and the submit omits `template`; the server copies
	// the binding as the system's choice, as legacy. Supplied directly, or held before READ was lost, its id is FORBIDDEN.
	var defaults struct {
		Data struct {
			TemplateDefaults []struct {
				Slot     string
				Template *struct{ ID uuid.UUID }
			}
		}
		Errors []struct{ Message string }
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})))
	}))
	body, err := json.Marshal(map[string]any{"query": `query($root:UUID!){templateDefaults(scope:$root){slot template{id}}}`,
		"variables": map[string]any{"root": f.eco1}})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(response.Body).Decode(&defaults))
	require.NoError(t, response.Body.Close())
	server.Close()
	require.Empty(t, defaults.Errors)
	require.Len(t, defaults.Data.TemplateDefaults, 1)
	require.Equal(t, "subspace_default", defaults.Data.TemplateDefaults[0].Slot)
	require.Nil(t, defaults.Data.TemplateDefaults[0].Template, "masked: the caller may not READ it")
	// with the platform's own slot unbound, the copy can only come from the masked root binding
	bind(`DELETE FROM template_default d WHERE d.owner_entity_id=platform_id() AND d.slot='subspace'`)
	require.Equal(t, platformSubspace, origin(f.create(t, f.admin, input)), "the masked root binding, copied as the system's choice")
	f.refused(t, f.admin, map[string]any{"parent": f.eco1.String(), "template": platformSubspace.String(), "blueprint": blueprint("Unreadable default", nil)}, "FORBIDDEN")
	bind(`INSERT INTO template_default(owner_entity_id,slot,template_id) SELECT platform_id(),'subspace',$1`, platformSubspace)
	// a bound default without its body names its slot and stops there, though the platform's subspace is ready
	unready := f.unreadyTemplate(t, f.eco1, `{"level":1}`)
	bind(rebind, f.eco1, unready)
	require.Equal(t, "subspace_default", f.refused(t, f.admin, input, "DEFAULT_UNAVAILABLE").Errors[0].Extensions.Slot)
	bind(`DELETE FROM template_default d WHERE d.owner_entity_id=$1 AND d.slot='subspace_default'`, f.eco1)
	bind(`DELETE FROM template_default d WHERE d.owner_entity_id=platform_id() AND d.slot='subspace'`)
	require.Equal(t, "subspace_default", f.refused(t, f.admin, input, "DEFAULT_UNAVAILABLE").Errors[0].Extensions.Slot,
		"no binding resolves")
	f.refused(t, f.outsider, input, "FORBIDDEN") // the gate is told before the slot
}

func TestCreateSubspaceFromPlatformL2DefaultOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `DELETE FROM template_default WHERE owner_entity_id=platform_id() AND slot='subspace'`)
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	bound := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	names := []string{"Discover", "Discuss", "Decide", "Deliver"}
	stages := make([]app.ChoiceInput, 0, len(names))
	for i, name := range names {
		stages = append(stages, app.ChoiceInput{Key: name, Value: name, SortOrder: int32(i), Settings: []byte(`{}`)})
	}
	root, err := (app.Creation{Repo: store}).CreateTemplate(bound, entity.PlatformID, core, app.NewTemplate{
		Profile: app.CreationProfile{Name: "Custom subspace template"}, Kind: "space", Slot: "subspace", Level: 2,
		Body: app.SpaceBody{Profile: app.CreationProfile{Name: "Custom body"},
			Settings: []byte(`{}`), Flow: []byte(`{"min":1,"max":8}`), Stages: stages,
			Facts: map[string]any{"allow_subspaces": true, "allow_callouts": true, "inherit_membership": true, "parent_rights_policy": "inherit", "membership_policy": "open"}},
	})
	require.NoError(t, err)
	parent := f.eco1
	for _, depth := range []int{1, 2} {
		created := f.create(t, f.eco1Admin, map[string]any{"parent": parent, "blueprint": blueprint("Use the custom default", nil)})
		require.Empty(t, created.Errors)
		require.NotNil(t, created.Data.CreateSpace)
		node := created.Data.CreateSpace.Node
		require.Equal(t, depth, node.Depth)
		var origin uuid.UUID
		var copied []string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT s.origin_template_id,array_agg(c.value ORDER BY c.sort_order,c.id)
 FROM space s JOIN choice_set cs ON cs.owner_entity_id=s.id JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE s.id=$1 GROUP BY s.origin_template_id`, node.ID).Scan(&origin, &copied))
		require.Equal(t, root, origin)
		require.Equal(t, names, copied)
		parent = node.ID
	}
}

// unreadyTemplate is a space template without its body under owner.
func (f *createSpaceFixture) unreadyTemplate(t *testing.T, owner uuid.UUID, settings string) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind,settings) SELECT create_entity_with_profile('template',$1,NULL,'Unready template',p_created_by=>(SELECT created_by FROM entity WHERE id=$1)),'space',$2::jsonb
 RETURNING id`, owner, settings).Scan(&id))
	return id
}

// F1's READ on an external reference target is read once, with the reference capture. The actor reads the
// target, a post in another account's private space, only through its membership of that space (grant rule 87,
// cascading: inherited READ): without it the reference is omitted, with it the reference is kept.
func TestCreateSpaceReadsReferenceTargetsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	ctx := t.Context()
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	bound := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var stranger, account, parent, target, body uuid.UUID // target: a post in parent
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM (SELECT create_user_graph(NULL,$1,'Read','Stranger','Read stranger') g) x`,
		uuid.NewString()+"@example.test").Scan(&stranger, &account))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Private parent','{"allow_subspaces":true,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$2,$3)`,
		"read-parent-"+uuid.NewString()[:8], account, stranger).Scan(&parent))
	require.NoError(t, tx.QueryRow(ctx, `WITH s AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT $1,a.id,COALESCE(a.options->>'instance_name','default'),cs.settings FROM attribute_type a JOIN choice_set cs ON cs.attribute_type_id=a.id
 AND cs.owner_entity_id=$3 WHERE a.namespace='core' AND a.name='stage' RETURNING id), c AS (INSERT INTO choice(choice_set_id,value,sort_order,created_by)
 SELECT id,'Backlog',0,$2 FROM s RETURNING id)
 INSERT INTO post(id,stage_id,content_kind,sort_order,settings,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,'Read through the space',NULL,NULL,$2),c.id,'text',0,'{}','{}' FROM c RETURNING id`,
		parent, stranger, f.eco1).Scan(&target))
	require.NoError(t, tx.QueryRow(ctx, `SELECT b.id FROM template_default d JOIN entity b ON b.parent_id=d.template_id
 AND b.entity_type='space' WHERE d.slot='space_l0' AND d.owner_entity_id=platform_id()`).Scan(&body))
	_, err = tx.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'item')`, body, target)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	creation := app.Creation{Repo: store}
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store},
			SpaceCreate: &creation}}}), true, false)
	f.planned(t, f.account, 3, 0)
	input := map[string]any{"account": f.account.String(), "blueprint": blueprint("Reads its references", nil)}
	kept := func(result createSpaceResult) int {
		require.Empty(t, result.Errors)
		return f.count(t, `SELECT count(*) FROM entity_reference WHERE owner_entity_id=$1 AND target_entity_id=$2`, result.Data.CreateSpace.Node.ID, target)
	}
	result := f.create(t, f.admin, input)
	require.Equal(t, []struct{ Path, Code string }{{"n1/references/0", "REFERENCE_UNAVAILABLE"}}, result.Data.CreateSpace.Omissions,
		"no membership of the parent")
	require.Zero(t, kept(result))
	require.NoError(t, app.Creation{Repo: store}.AssignRole(bound, core, f.admin, parent, "member"))
	result = f.create(t, f.admin, input)
	require.Empty(t, result.Data.CreateSpace.Omissions)
	require.Equal(t, 1, kept(result), "readable through the membership")
}

// The create-space dialog's documents, verbatim (client-web src/domain/space/components/CreateSpace/hooks/
// spacePlans/CreateSpaceAccount.v2.graphql and CreateSpaceVisualConstraints.v2.graphql).
const createSpaceAccountDocument = `# "Plans (L0)": the hosting account's canCreate and the space plans.
fragment CreateSpaceAccount on AccountSummary {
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
}
`

const createSpaceVisualConstraintsDocument = `query CreateSpaceVisualConstraints {
  config { visualConstraints { name minWidth maxWidth minHeight maxHeight aspectRatio minAspectRatio maxAspectRatio allowedTypes } }
}
`

// The L0 dialog's plans and visual constraints, sent as the client sends them: a registered user
// reads the space plans under READ on the licensing umbrella (grant 206), the entitlement catalogue
// and the visual constraints from the public configuration; anonymous is refused the plans.
func TestCreateSpaceDialogPlansAndVisualConstraintsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	public, err := app.NewPublicConfig(t.Context(), store, configTestOptions())
	require.NoError(t, err)
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Config: public,
			Plan: &app.PlanService{Repo: store.Plans(), Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zaptest.NewLogger(t)}}}}}), true, false)
	type answer struct {
		Data struct {
			Plans []struct {
				Name         string
				Enabled      bool
				Entitlements []struct{ Name string }
			}
			Config struct {
				EntitlementCatalog []struct {
					Name          string
					CreationKinds []struct{ EntityType, Kind string }
				}
				VisualConstraints []struct {
					Name         string
					MaxWidth     int
					AllowedTypes []string
				}
			}
		}
		Errors []struct {
			Path       []any
			Extensions struct{ Code string }
		}
	}
	ask := func(actor app.ActorContext, document, operation string) answer {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": document, "operationName": operation})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result answer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	member := app.ActorContext{Requester: f.member, Effective: f.member}
	plans := ask(member, createSpaceAccountDocument, "CreateSpacePlans")
	require.Empty(t, plans.Errors)
	names := map[string]bool{}
	for _, plan := range plans.Data.Plans {
		names[plan.Name] = true
	}
	require.True(t, names["SPACE_LICENSE_FREE"] && names["SPACE_LICENSE_PLUS"], "the space plans")
	require.NotEmpty(t, plans.Data.Config.EntitlementCatalog)
	kinds := 0
	for _, entry := range plans.Data.Config.EntitlementCatalog {
		kinds += len(entry.CreationKinds)
	}
	require.Positive(t, kinds, "the catalogue names what each entitlement creates")
	refused := ask(app.ActorContext{Anonymous: true}, createSpaceAccountDocument, "CreateSpacePlans")
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code, "no anonymous READ on the licensing node")
	visuals := ask(member, createSpaceVisualConstraintsDocument, "CreateSpaceVisualConstraints")
	require.Empty(t, visuals.Errors)
	require.NotEmpty(t, visuals.Data.Config.VisualConstraints)
	for _, constraint := range visuals.Data.Config.VisualConstraints {
		require.NotEmpty(t, constraint.Name)
		require.Positive(t, constraint.MaxWidth)
		require.NotEmpty(t, constraint.AllowedTypes)
	}
}

func TestCreateSpaceCopiesTemplateEventThroughPostFactoryOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	require.NoError(t, app.Creation{Repo: store}.AssignRole(
		app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), core, f.admin, f.eco1, "member"))
	template, _ := f.templateTree(t)
	var body uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, f.treePost).Scan(&body))
	spaceFile := f.templateReference(t, body)
	postFile := f.templateReference(t, f.treePost)
	f.planned(t, f.account, 2, 0)
	starts := time.Date(2027, time.February, 15, 14, 30, 0, 0, time.UTC)
	ends := starts.Add(time.Hour)
	_, err = f.pool.Exec(t.Context(), `UPDATE post SET content_kind='event',starts_at=$2,ends_at=$3,timezone='Europe/Amsterdam',roll_up=true WHERE id=$1`, f.treePost, starts, ends)
	require.NoError(t, err)
	result := f.create(t, f.admin, map[string]any{
		"account": f.account, "template": template, "blueprint": blueprint("Copy a scheduled template", nil),
	})
	require.Empty(t, result.Errors)
	var origin, copiedPost uuid.UUID
	var copiedStarts, copiedEnds time.Time
	var timezone string
	var rollUp bool
	var sortOrder int
	err = f.pool.QueryRow(t.Context(), `SELECT p.id,p.origin_template_id,p.starts_at,p.ends_at,p.timezone,p.roll_up,p.sort_order
 FROM post p JOIN entity e ON e.id=p.id WHERE e.parent_id=$1 AND p.content_kind='event'`, result.Data.CreateSpace.Node.ID).
		Scan(&copiedPost, &origin, &copiedStarts, &copiedEnds, &timezone, &rollUp, &sortOrder)
	require.NoError(t, err)
	require.Equal(t, template, origin)
	require.True(t, copiedStarts.Equal(starts))
	require.True(t, copiedEnds.Equal(ends))
	require.Equal(t, "Europe/Amsterdam", timezone)
	require.True(t, rollUp)
	require.Equal(t, -1, sortOrder)
	for owner, source := range map[uuid.UUID]uuid.UUID{result.Data.CreateSpace.Node.ID: spaceFile, copiedPost: postFile} {
		var file uuid.UUID
		var uri string
		err := f.pool.QueryRow(t.Context(), `SELECT f.id,l.uri FROM link l JOIN file f ON f.id=l.file_id AND f.owner_entity_id=l.owner_entity_id
 JOIN file source ON source.id=$2 AND f.content_hash=source.content_hash
 WHERE l.owner_entity_id=$1 AND f.bucket_id=entity_bucket($1)`, owner, source).Scan(&file, &uri)
		require.NoError(t, err)
		require.NotEqual(t, source, file)
		require.Equal(t, "/api/files/"+file.String(), uri)
	}
}

func (f *createSpaceFixture) templateReference(t *testing.T, owner uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	blob := sha256.Sum256([]byte(uuid.NewString()))
	_, err := f.pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, blob[:], uuid.NewString())
	require.NoError(t, err)
	var file uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(entity_bucket($1),$2,'image/png',1,'template.png',$3,'{"format":"png","format_version":1}') RETURNING id`,
		owner, blob[:], f.admin).Scan(&file))
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, owner, file)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
 SELECT $1,a.id,$3,$2,$4 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='reference'`,
		owner, file, "/api/files/"+file.String(), f.admin)
	require.NoError(t, err)
	return file
}

func TestCreateSpaceTutorialsAppendOnlyBoundPostsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	f.planned(t, f.account, 2, 0)
	ctx := t.Context()
	input := map[string]any{"account": f.account, "tutorials": true, "blueprint": blueprint("Install tutorials", nil)}
	_, err := f.pool.Exec(ctx, `DELETE FROM template_default WHERE owner_entity_id=platform_id() AND slot='tutorials'`)
	require.NoError(t, err)
	f.refused(t, f.admin, input, "VALIDATION")

	tutorial, _ := f.templateTree(t)
	_, err = f.pool.Exec(ctx, `INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'tutorials',$1)`, tutorial)
	require.NoError(t, err)
	result := f.create(t, f.admin, input)
	require.Empty(t, result.Errors)
	root := result.Data.CreateSpace.Node.ID
	var inherited int
	var stage string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.sort_order,c.value FROM post p JOIN choice c ON c.id=p.stage_id
 JOIN entity e ON e.id=p.id WHERE e.parent_id=$1 AND p.origin_template_id=$2`, root, tutorial).Scan(&inherited, &stage))
	var baseline int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT COALESCE(max(p.sort_order),-1) FROM post p JOIN entity e ON e.id=p.id
 WHERE e.parent_id=$1 AND p.origin_template_id IS DISTINCT FROM $2`, root, tutorial).Scan(&baseline))
	require.Greater(t, inherited, baseline)
	require.NotEmpty(t, stage)
	require.Zero(t, f.count(t, `SELECT count(*) FROM space s JOIN entity e ON e.id=s.id
 WHERE e.parent_id=$1 AND s.origin_template_id=$2`, root, tutorial))
}

func TestCreateSpaceUsesBundledTutorialStagesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	result := f.create(t, f.admin, map[string]any{
		"account": f.account, "tutorials": true, "blueprint": blueprint("Bundled tutorials", nil),
	})
	require.Empty(t, result.Errors)
	rows, err := f.pool.Query(t.Context(), `SELECT p.display_name, c.value
 FROM template_default d JOIN post t ON t.origin_template_id=d.template_id
 JOIN entity e ON e.id=t.id JOIN profile p ON p.entity_id=t.id JOIN choice c ON c.id=t.stage_id
 WHERE d.owner_entity_id=platform_id() AND d.slot='tutorials' AND e.parent_id=$1`, result.Data.CreateSpace.Node.ID)
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var title, stage string
		require.NoError(t, rows.Scan(&title, &stage))
		got[title] = stage
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]string{
		"👋 Welcome to your space!": "Home", "⚙️ Set it up your way!": "Home",
		"🧩 Collaboration tools": "Home", "🧹 Cleaning up": "Home", "🤝 Set up your Community": "Community",
		"↪️ Subspaces": "Subspaces", "📚 The Knowledge Base": "Knowledge",
	}, got)
}

// The user, 2026-12-24 (#273): "a, and make inactive spaces count toward the limit". Whoever may create a top-level
// space may start it INACTIVE; it takes a hosted-space slot, and only ACCOUNT_LICENSE_MANAGE activates it later.
func TestCreateInactiveSpaceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	account := f.account.String()
	for _, status := range []string{"DEMO", "ARCHIVED"} {
		f.refused(t, f.admin, map[string]any{"account": account, "status": status, "blueprint": blueprint("Not a start", nil)}, "VALIDATION")
	}
	f.refused(t, f.member, map[string]any{"parent": f.eco1.String(), "status": "INACTIVE", "blueprint": blueprint("Subspace", nil)}, "VALIDATION")
	created := f.create(t, f.admin, map[string]any{"account": account, "status": "INACTIVE", "blueprint": blueprint("Registered initiative", nil)})
	require.Empty(t, created.Errors)
	space := created.Data.CreateSpace.Node.ID
	status := func() (value string) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='visibility'`,
			space).Scan(&value))
		return value
	}
	require.Equal(t, "inactive", status())
	require.Equal(t, 1, f.count(t, `SELECT usage FROM account_entitlements(ARRAY[$1::uuid]) WHERE entitlement='account-space-free'`, f.account),
		"the inactive space takes the account's one free slot")
	f.refused(t, f.admin, map[string]any{"account": account, "plan": f.freePlan.String(), "blueprint": blueprint("Over the limit", nil)}, "ENTITLEMENT")

	activate := func(actor uuid.UUID) []string {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Requester: actor, Effective: actor})))
		}))
		defer server.Close()
		body, err := json.Marshal(map[string]any{"query": `mutation($id:UUID!){setSpaceStatus(id:$id,event:"activate"){id}}`,
			"variables": map[string]any{"id": space}})
		require.NoError(t, err)
		response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		var result struct {
			Errors []struct{ Extensions struct{ Code string } }
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		codes := make([]string, 0, len(result.Errors))
		for _, e := range result.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		return codes
	}
	require.Equal(t, []string{"FORBIDDEN"}, activate(f.admin), "its creator holds no ACCOUNT_LICENSE_MANAGE")
	require.Equal(t, "inactive", status())
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`, f.outsider)
	require.NoError(t, err)
	require.Empty(t, activate(f.outsider))
	require.Equal(t, "active", status())
}

// A template's body space is read with the template faces, after the page: its Space.subspaces still lists its children,
// each nesting one more level (#142).
func TestTemplateBodySubspacesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	template, a1 := f.templateTree(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Requester: f.eco1Admin, Effective: f.eco1Admin})))
	}))
	defer server.Close()
	body, err := json.Marshal(map[string]any{"query": `query($id:UUID!){node(id:$id){... on Template{body{... on Space{id
	 subspaces{about{displayName} subspaces{id}}}}}}}`, "variables": map[string]any{"id": template}})
	require.NoError(t, err)
	response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	var result struct {
		Data struct {
			Node *struct {
				Body *struct {
					Subspaces []struct {
						About     struct{ DisplayName string }
						Subspaces []struct{ ID uuid.UUID }
					}
				}
			}
		}
		Errors []json.RawMessage
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Empty(t, result.Errors)
	require.NotNil(t, result.Data.Node)
	require.NotNil(t, result.Data.Node.Body)
	children := result.Data.Node.Body.Subspaces
	require.Len(t, children, 2, "%+v", children)
	require.Equal(t, "Child A", children[0].About.DisplayName)
	require.Equal(t, "Child B", children[1].About.DisplayName)
	require.Equal(t, []struct{ ID uuid.UUID }{{a1}}, children[0].Subspaces)
	require.Empty(t, children[1].Subspaces)
}
