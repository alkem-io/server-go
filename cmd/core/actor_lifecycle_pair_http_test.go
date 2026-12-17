package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

const parkActorWitness = `mutation($id:UUID!,$mode:ParkMode!){parkActor(id:$id,mode:$mode){id mode}}`

func TestActorLifecycleParksAndRestoresOnlyPairedAccounts(t *testing.T) {
	t.Parallel()
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, st *postgres.Store) { store = st })
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
VALUES ($1,platform_id(),'users-admin'),($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	organization := uuid.New()
	_, err = f.pool.Exec(ctx, `SELECT create_organization(NULL,'Parking organisation',
 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>true)`, f.admin, organization, uuid.New())
	require.NoError(t, err)
	// The organization account route loads the same actor face before its hosted list.
	orgFace := f.do(t, f.admin, `query($id:UUID!){node(id:$id){id ... on Organization {can {invite}}}}`, map[string]any{"id": organization})
	require.Empty(t, orgFace.Errors)
	require.Contains(t, string(orgFace.Data), `"invite":true`)
	accountOf := func(owner uuid.UUID) uuid.UUID {
		t.Helper()
		var account uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, owner).Scan(&account))
		return account
	}
	park := func(id uuid.UUID, mode string) []string {
		t.Helper()
		result := f.do(t, f.admin, parkActorWitness, map[string]any{"id": id, "mode": mode})
		t.Logf("paired or direct account %s: %d SQL sends + %d controls", mode, result.Extensions.SQLQueries, result.Extensions.SQLControls)
		return result.codes()
	}
	restore := func(id uuid.UUID) []string {
		t.Helper()
		err := restoreActorForTest(t, store, f.admin, id)
		if err == nil {
			return nil
		}
		var refused *app.ParkingRefusal
		require.ErrorAs(t, err, &refused)
		return []string{refused.Code}
	}
	assertShape := func(id, owner uuid.UUID, kind, from, mode string) {
		t.Helper()
		var gotKind, gotFrom, gotMode string
		var parent uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.entity_type::text,COALESCE(p.parked_from::text,''),
 COALESCE(p.mode,''),e.parent_id FROM entity e LEFT JOIN parked_actor p USING(id) WHERE e.id=$1`, id).
			Scan(&gotKind, &gotFrom, &gotMode, &parent))
		require.Equal(t, []string{kind, from, mode}, []string{gotKind, gotFrom, gotMode})
		if owner != uuid.Nil {
			require.Equal(t, owner, parent)
		}
	}
	for _, owner := range []struct {
		id   uuid.UUID
		kind string
	}{{f.member, "user"}, {organization, "organization"}} {
		account := accountOf(owner.id)
		var assignment uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id,expires_at)
 SELECT id,$1,now()+interval '1 day' FROM license_plan WHERE scope='account' LIMIT 1 RETURNING id`, account).Scan(&assignment))
		hasPlan := func(want bool) {
			t.Helper()
			var exists bool
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM plan_assignment WHERE id=$1 AND target_entity_id=$2 AND expires_at IS NOT NULL)`, assignment, account).Scan(&exists))
			require.Equal(t, want, exists)
		}
		if owner.kind == "organization" { // an organization is parked in scrub mode only
			require.Equal(t, []string{"VALIDATION"}, park(owner.id, "KEPT"))
		} else {
			require.Empty(t, park(owner.id, "KEPT"))
			assertShape(owner.id, uuid.Nil, "parked_actor", owner.kind, "kept")
			assertShape(account, owner.id, "parked_actor", "account", "kept")
			hasPlan(true)
			require.Equal(t, []string{"PARKED_PARENT"}, restore(account))
			require.Empty(t, restore(owner.id))
		}
		assertShape(owner.id, uuid.Nil, owner.kind, "", "")
		assertShape(account, owner.id, "account", "", "")
		hasPlan(true)
		scrubActorForTest(t, store, f.admin, owner.id)
		assertShape(owner.id, uuid.Nil, "parked_actor", owner.kind, "scrub")
		assertShape(account, owner.id, "parked_actor", "account", "scrub")
		hasPlan(false)
	}
	account := accountOf(f.outsider)
	require.Empty(t, park(account, "KEPT"))
	require.Empty(t, park(f.outsider, "KEPT"))
	require.Empty(t, restore(f.outsider))
	assertShape(account, f.outsider, "parked_actor", "account", "kept")
	require.Empty(t, restore(account))
	assertShape(account, f.outsider, "account", "", "")

	require.Equal(t, []string{"ACCOUNT_DELETION_BLOCKED"}, park(accountOf(f.admin), "KEPT"))
}

func TestActorLifecyclePairedKeepBudget(t *testing.T) {
	// Serial: asserts a latency budget.
	f := newFileFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	n := testkit.BudgetWarmups + testkit.BudgetMeasurements
	samples := make([]testkit.BudgetSample, 0, n)
	for range n {
		var subject uuid.UUID
		label := "scrub-" + uuid.NewString()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Park','Budget','Parking budget')->>'user_id')::uuid`, label, label+"@test.invalid").Scan(&subject))
		before := time.Now()
		result := f.do(t, f.admin, parkActorWitness, map[string]any{"id": subject, "mode": "KEPT"})
		samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQLQueries, SQLControls: result.Extensions.SQLControls, Elapsed: time.Since(before)})
		require.Empty(t, result.Errors)
	}
	testkit.AssertBudget(t, parkActorWitness, "KEPT user and owned account", samples)
	durations := make([]time.Duration, 0, testkit.BudgetMeasurements)
	for _, sample := range samples[testkit.BudgetWarmups:] {
		durations = append(durations, sample.Elapsed)
	}
	slices.Sort(durations)
	t.Logf("paired KEPT p95 %s on the dev host", durations[(95*len(durations)+99)/100-1])
}

// A KEPT request that reaches an actor already parked KEPT (an inactive provider observation, a retry) keeps its retained data.
func TestActorLifecycleKeptRequestOfAKeptActorKeepsItsData(t *testing.T) {
	t.Parallel()
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, st *postgres.Store) { store = st })
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES ($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	require.Empty(t, f.do(t, f.admin, parkActorWitness, map[string]any{"id": f.member, "mode": "KEPT"}).Errors)
	acting := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	require.NoError(t, store.WithActorLifecycle(acting, func(ctx context.Context, tx app.ActorLifecycleTx) error {
		state, err := tx.LifecycleState(ctx, f.member, app.ParkKept)
		require.NoError(t, err)
		require.Equal(t, app.ParkKept, state.Mode)
		_, err = tx.ParkActor(ctx, f.member, state, app.ParkKept, f.admin, nil)
		return err
	}))
	var mode string
	var retained bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT mode,retained<>'{}'::jsonb FROM parked_actor WHERE id=$1`, f.member).Scan(&mode, &retained))
	require.Equal(t, "kept", mode)
	require.True(t, retained)
}
