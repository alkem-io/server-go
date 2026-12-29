package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

const deletePreflightDocument = `query($id:UUID!){deletePreflight(id:$id){allowed truncated sessionFresh externalSubscriptionLinked
 blockers{kind resourceKind count samples{url selfResolvable node{id}}}}}`

type deletePreflightResult struct {
	Data *struct {
		DeletePreflight *struct {
			Allowed, Truncated         bool
			SessionFresh               *bool
			ExternalSubscriptionLinked *bool
			Blockers                   []struct {
				Kind, ResourceKind string
				Count              int
				Samples            []struct {
					URL            string
					SelfResolvable bool
					Node           struct{ ID uuid.UUID }
				}
			}
		}
	}
	Errors     []struct{ Extensions struct{ Code string } }
	Extensions struct {
		SQL int `json:"sqlQueries"`
	}
}

// deletePreflight(id): each declared blocker kind is a relation of the node whose
// resource_kinds type its blocking targets; the decision and the samples cover every member (#237 A-O03 removes legacy's
// cap of 25), each sample named only with a face and URL; the gate is the delete's own, masked as checkVisibleAction masks it.
func TestDeletePreflightOverHTTP(t *testing.T) {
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
	bound := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	creation := app.Creation{Repo: store}
	user := func() (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Delete','Preflight','Delete preflight')->>'user_id')::uuid`,
			uuid.NewString()+"@example.test").Scan(&id))
		return id
	}
	space := func(parent uuid.UUID, account *uuid.UUID) uuid.UUID {
		handle := "dp-" + uuid.NewString()[:10]
		id, err := creation.CreateSpace(bound, parent, core, app.NewSpace{Handle: &handle, Account: account, Profile: app.CreationProfile{Name: "Preflight " + handle}})
		require.NoError(t, err)
		return id
	}
	grant := func(actor, resource uuid.UUID, role string) {
		require.NoError(t, creation.AssignRole(bound, core, actor, resource, credential.Role(role)))
	}
	usersAdmin, owner, member, outsider := user(), user(), user(), user()
	grant(usersAdmin, entity.PlatformID, "users-admin")
	grant(owner, f.org, "owner")
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{DeletePreflight: &app.DeletePreflightService{Repo: store, Reader: store}}}}), true, false)
	askDocument := func(document string, actor uuid.UUID, id uuid.UUID) deletePreflightResult {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": document, "variables": map[string]any{"id": id}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor,
			Authentication: app.SessionInfo{Authenticated: true, Fresh: true}}), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result deletePreflightResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	ask := func(actor uuid.UUID, id uuid.UUID) deletePreflightResult {
		t.Helper()
		return askDocument(deletePreflightDocument, actor, id)
	}
	blockers := func(t *testing.T, result deletePreflightResult) map[string]int {
		t.Helper()
		require.Empty(t, result.Errors)
		counts := map[string]int{}
		for _, blocker := range result.Data.DeletePreflight.Blockers {
			counts[blocker.Kind+"/"+blocker.ResourceKind] = blocker.Count
			require.LessOrEqual(t, len(blocker.Samples), blocker.Count)
			for _, sample := range blocker.Samples {
				require.NotEmpty(t, sample.URL, "a sample is named only with its URL")
			}
		}
		return counts
	}

	t.Run("child spaces past the old sample cap", func(t *testing.T) {
		parent := space(entity.PlatformID, &f.account)
		admin := user()
		grant(admin, parent, "admin")
		for range 30 {
			space(parent, nil)
		}
		samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
		var result deletePreflightResult
		for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
			start := time.Now()
			result = ask(admin, parent)
			samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQL, Elapsed: time.Since(start)})
		}
		require.Equal(t, map[string]int{"CHILD_SPACES/space": 30}, blockers(t, result))
		preflight := result.Data.DeletePreflight
		require.Len(t, preflight.Blockers[0].Samples, 30, "every child, past legacy's 25")
		require.False(t, preflight.Truncated)
		require.False(t, preflight.Allowed)
		require.Nil(t, preflight.SessionFresh, "sessionFresh only when the node is the viewer")
		require.Equal(t, 3, result.Extensions.SQL, "the bound session, the preflight statement and one sample page")
		testkit.AssertBudget(t, deletePreflightDocument, "a space with 30 subspaces", samples)
	})

	t.Run("an organization's hosted items, one group per target type", func(t *testing.T) {
		space(entity.PlatformID, &f.account)
		var aiServer uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='ai_server'`).Scan(&aiServer))
		knowledge := "Knowledge"
		_, err := creation.CreateVirtualContributor(bound, f.account, aiServer, core, app.NewContributor{
			Profile: app.CreationProfile{Name: "Hosted VC"}, Engine: "guidance", KnowledgeKind: "external", KnowledgeName: knowledge,
			PersonaConfig: json.RawMessage(`{"prompts":[]}`), Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
		require.NoError(t, err)
		var hub uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO innovation_hub(id,subdomain) VALUES(create_entity_with_profile('innovation_hub',$1,$2,'Hosted hub',NULL,NULL,$3),$4) RETURNING id`,
			f.account, "dp-hub-"+uuid.NewString()[:8], core, "dphub"+uuid.NewString()[:6]).Scan(&hub))
		_, err = creation.CreateInnovationPack(bound, f.account, core, app.NewPack{Profile: app.CreationProfile{Name: "Hosted pack"}, DiscoveryScope: "public"})
		require.NoError(t, err)
		result := ask(owner, f.org) // an organization is preflighted by its deleters, not the Users Admin
		counts := blockers(t, result)
		require.GreaterOrEqual(t, counts["HOSTED/space"], 1)
		require.Equal(t, 1, counts["HOSTED/virtual_contributor"])
		require.Equal(t, 1, counts["HOSTED/innovation_pack"])
		require.Equal(t, 1, counts["HOSTED/innovation_hub"])
		require.False(t, result.Data.DeletePreflight.Allowed, "an actor is refused deletion while it hosts items")
		hubShown := false
		for _, blocker := range result.Data.DeletePreflight.Blockers {
			for _, sample := range blocker.Samples {
				hubShown = hubShown || sample.Node.ID == hub
			}
		}
		require.True(t, hubShown, "each hosted item is named by its face and URL")
		_, ownedAccounts := counts["OWNED_ACCOUNTS/account"]
		require.False(t, ownedAccounts, "OWNED_ACCOUNTS has no declared row and is never computed")
	})

	t.Run("inside the delete's own transaction", func(t *testing.T) {
		// a delete intent calls DeleteBlockers again in its transaction: the decision reads that transaction's state
		parent := space(entity.PlatformID, &f.account)
		admin := user()
		grant(admin, parent, "admin")
		acting := app.WithActor(ctx, app.ActorContext{Requester: admin, Effective: admin})
		rollback := errors.New("rolled back")
		err := store.WithTx(acting, func(ctx context.Context, tx app.Transaction) error {
			if err := tx.Exec(ctx, `SELECT create_space_graph($1,$2,'Uncommitted child','{"visibility":"active"}'::jsonb,NULL,$3)`,
				parent, "dp-tx-"+uuid.NewString()[:8], admin); err != nil {
				return err
			}
			inside, err := app.DeleteBlockers(ctx, tx.(app.DeletePreflightRows), parent, 0) // the decision alone, no samples
			require.NoError(t, err)
			require.False(t, inside.Allowed, "the child written in this transaction blocks the delete")
			require.Equal(t, 1, inside.Blockers[0].Total)
			require.Empty(t, inside.Blockers[0].Samples, "a write reads no presentation rows")
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		after := ask(admin, parent)
		require.Empty(t, blockers(t, after), "rolled back with its transaction")
		require.True(t, after.Data.DeletePreflight.Allowed)
	})

	t.Run("the last owner of an organization deleting itself", func(t *testing.T) {
		result := ask(owner, owner)
		require.Equal(t, map[string]int{"LAST_HOLDER/organization": 1}, blockers(t, result))
		require.False(t, result.Data.DeletePreflight.Allowed)
		require.NotNil(t, result.Data.DeletePreflight.SessionFresh)
		require.True(t, *result.Data.DeletePreflight.SessionFresh)
		detail := askDocument(`query($id:UUID!){deletePreflight(id:$id){blockers{samples{node{... on Organization{website}}}}}}`, owner, owner)
		require.Empty(t, detail.Errors, "a sample's detail fields ride the root's relation batch (invariant I3)")
	})

	t.Run("the sole live holder, each organization once", func(t *testing.T) {
		// isolated declaration: owner also declared for a VC co-owner, a second rule row matching the role
		_, err := f.pool.Exec(ctx, `CREATE TEMP TABLE extra_owner AS SELECT * FROM credential_allowed_role
 WHERE resource_type='organization' AND role::text='owner' AND resource_id IS NULL AND actor_type::text='(exact,user)';
 UPDATE extra_owner SET actor_type=ROW('exact','virtual_contributor')::authz_actor_selector;
 INSERT INTO credential_allowed_role SELECT * FROM extra_owner`)
		require.NoError(t, err)
		var aiServer uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='ai_server'`).Scan(&aiServer))
		coOwner, err := creation.CreateVirtualContributor(bound, f.account, aiServer, core, app.NewContributor{
			Profile: app.CreationProfile{Name: "Co-owner VC"}, Engine: "guidance", KnowledgeKind: "external", KnowledgeName: "Knowledge",
			PersonaConfig: json.RawMessage(`{"prompts":[]}`), Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
		require.NoError(t, err)
		grant(coOwner, f.org, "owner")
		// a disabled co-owner is no live holder, and the organization counts once; a ready one keeps it owned
		for status, want := range map[string]map[string]int{"disabled": {"LAST_HOLDER/organization": 1}, "ready": {}} {
			_, err := f.pool.Exec(ctx, `UPDATE agent SET status=$2 WHERE id=$1`, coOwner, status)
			require.NoError(t, err)
			require.Equal(t, want, blockers(t, ask(owner, owner)), status)
		}
		// the node itself must be live: the VC as the organization's sole owner blocks its own deletion only while live
		_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='owner'`, owner, f.org)
		require.NoError(t, err)
		grant(usersAdmin, f.org, "admin") // reads the VC its organization's account hosts
		for status, want := range map[string]map[string]int{"ready": {"LAST_HOLDER/organization": 1}, "disabled": {}} {
			_, err := f.pool.Exec(ctx, `UPDATE agent SET status=$2 WHERE id=$1`, coOwner, status)
			require.NoError(t, err)
			result := ask(usersAdmin, coOwner)
			require.Equal(t, want, blockers(t, result), status)
			require.Nil(t, result.Data.DeletePreflight.ExternalSubscriptionLinked, "%s: an accountless hosted VC has no linkage", status)
		}
	})

	t.Run("an actor's subscription link", func(t *testing.T) {
		linked := func(actor, node uuid.UUID) *bool {
			t.Helper()
			result := ask(actor, node)
			require.Empty(t, result.Errors)
			return result.Data.DeletePreflight.ExternalSubscriptionLinked
		}
		require.Equal(t, new(false), linked(usersAdmin, f.org), "the organization's assignments carry no external reference")
		_, err := f.pool.Exec(ctx, `UPDATE plan_assignment SET external_ref='billing-1' WHERE target_entity_id=$1`, f.account)
		require.NoError(t, err)
		require.Equal(t, new(true), linked(usersAdmin, f.org), "an external reference on the deleted actor's account")
		spaceAdmin, node := user(), space(entity.PlatformID, &f.account)
		grant(spaceAdmin, node, "admin")
		require.Nil(t, linked(spaceAdmin, node), "null for a node without its own account (a space)")
		var aiServer uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='ai_server'`).Scan(&aiServer))
		vc, err := creation.CreateVirtualContributor(bound, f.account, aiServer, core, app.NewContributor{
			Profile: app.CreationProfile{Name: "Hosted VC"}, Engine: "guidance", KnowledgeKind: "external", KnowledgeName: "Knowledge",
			PersonaConfig: json.RawMessage(`{"prompts":[]}`), Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
		require.NoError(t, err)
		require.Nil(t, linked(usersAdmin, vc), "null for a hosted VC, an actor with no account of its own")
	})

	t.Run("a clean node is allowed", func(t *testing.T) {
		clean := user()
		result := ask(clean, clean)
		require.Empty(t, blockers(t, result))
		require.True(t, result.Data.DeletePreflight.Allowed)
		require.False(t, result.Data.DeletePreflight.Truncated)
	})

	t.Run("knowledge users decided over every VC", func(t *testing.T) { // KNOWLEDGE_USERS as the seed declares it
		var aiServer uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='ai_server'`).Scan(&aiServer))
		knowledgeSpace := space(entity.PlatformID, &f.account)
		admin := user()
		grant(admin, knowledgeSpace, "admin")
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'active')::authz_scalar WHERE entity_id=$1 AND fact_id='visibility'`, knowledgeSpace)
		require.NoError(t, err)
		grant(admin, f.account, "admin")
		otherHandle := "dp-other-" + uuid.NewString()[:8]
		_, otherAccount, err := creation.CreateOrganization(bound, entity.PlatformID, core, &otherHandle, app.CreationProfile{Name: "Other host"})
		require.NoError(t, err)
		vc := func(account uuid.UUID, name string) uuid.UUID {
			id, err := creation.CreateVirtualContributor(bound, account, aiServer, core, app.NewContributor{
				Profile: app.CreationProfile{Name: name}, Engine: "guidance", KnowledgeKind: "space", KnowledgeEntity: &knowledgeSpace,
				KnowledgeName: "Knowledge", PersonaConfig: json.RawMessage(`{"prompts":[]}`),
				Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
			require.NoError(t, err)
			_, err = f.pool.Exec(ctx, `UPDATE agent SET status='ready' WHERE id=$1`, id)
			require.NoError(t, err)
			return id
		}
		for i := range 29 {
			vc(f.account, fmt.Sprintf("Deletable VC %d", i))
		}
		stranger := vc(otherAccount, "Not the admin's VC")
		result := ask(admin, knowledgeSpace)
		require.Equal(t, 30, blockers(t, result)["KNOWLEDGE_USERS/virtual_contributor"])
		require.False(t, result.Data.DeletePreflight.Allowed, "one VC the admin may not delete blocks, whatever the samples show")
		var group = result.Data.DeletePreflight.Blockers[0]
		for _, blocker := range result.Data.DeletePreflight.Blockers {
			if blocker.Kind == "KNOWLEDGE_USERS" {
				group = blocker
			}
		}
		require.Equal(t, stranger, group.Samples[0].Node.ID, "the unresolvable VC is sampled first")
		require.False(t, group.Samples[0].SelfResolvable)
		grant(admin, otherAccount, "admin")
		require.True(t, ask(admin, knowledgeSpace).Data.DeletePreflight.Allowed, "with every VC deletable the delete is allowed")
	})

	t.Run("refusals are the delete's own, masked", func(t *testing.T) {
		private := space(entity.PlatformID, &f.account)
		grant(member, private, "member")
		unknown := ask(outsider, uuid.New())
		hidden := ask(outsider, private)
		require.Equal(t, "NOT_FOUND", unknown.Errors[0].Extensions.Code)
		require.Equal(t, unknown.Errors, hidden.Errors, "an unreadable node is refused exactly as an unknown id")
		require.Equal(t, "FORBIDDEN", ask(member, private).Errors[0].Extensions.Code)
	})
	t.Run("a blocker the deleter may not face is counted, never named", func(t *testing.T) {
		var aiServer uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='ai_server'`).Scan(&aiServer))
		hidden, err := creation.CreateVirtualContributor(bound, f.account, aiServer, core, app.NewContributor{
			Profile: app.CreationProfile{Name: "Hidden VC"}, Engine: "guidance", KnowledgeKind: "external", KnowledgeName: "Knowledge",
			PersonaConfig: json.RawMessage(`{"prompts":[]}`), Settings: json.RawMessage(`{"data_access_mode":"none","interaction_modes":[]}`)})
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'admins_only')::authz_scalar WHERE entity_id=$1 AND fact_id='who_may_read'`, hidden)
		require.NoError(t, err)
		// isolated: this database withholds READ_META on VCs, so the hosted VC is a member the deleter cannot face
		_, err = f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE target_type='virtual_contributor' AND privilege IN ('READ_META','READ')`)
		require.NoError(t, err)
		// type-level grants are loaded on a backend's first evaluator call: without fresh backends the deleted rows still
		// answer, as they did unseen while the old cap of 25 samples left this VC unsampled
		traced.Reset()
		result := ask(usersAdmin, f.org)
		require.Empty(t, result.Errors)
		total, named := sampleNamed(result, "virtual_contributor", hidden)
		require.Greater(t, total, 0, "the hidden VC is still counted")
		require.False(t, named, "a member without READ_META is never named")
		require.True(t, result.Data.DeletePreflight.Truncated, "the group counts more members than it names")
	})
}

// sampleNamed is a group's count and whether it names the given sample.
func sampleNamed(result deletePreflightResult, resourceKind string, id uuid.UUID) (total int, named bool) {
	for _, blocker := range result.Data.DeletePreflight.Blockers {
		if blocker.ResourceKind == resourceKind {
			total = blocker.Count
			for _, sample := range blocker.Samples {
				named = named || sample.Node.ID == id
			}
		}
	}
	return total, named
}
