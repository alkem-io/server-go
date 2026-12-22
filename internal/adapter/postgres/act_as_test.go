package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// grantActAs writes test data: the one act-as row its writer (after release) will write (entity = delegate, actor =
// delegator).
func grantActAs(t *testing.T, pool *pgxpool.Pool, delegator, delegate uuid.UUID, all bool, privileges []string, resources []uuid.UUID, reveal bool) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
	 SELECT $1,$2,id,'{}',ROW($3,$4::text[]::authz_privilege[],$5::uuid[],$6)::authz_delegation_mask FROM attribute_type
	 WHERE namespace='core' AND name='delegation_grant'
	 ON CONFLICT (entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET authz_delegation_mask=EXCLUDED.authz_delegation_mask`,
		delegate, delegator, all, privileges, resources, reveal)
	require.NoError(t, err)
}

// The acting resolver returns the admission's attribution from one call (BRIEF-act-as-v6 M1/M3): an acts_for role is
// structural agency and attributes the effective actor, also when a grant exists beside it; a grant row (test data: its
// writer is after release) attributes by its reveal-performer choice both ways; an associate (no acts_for, legacy
// actor.context.service.ts:78-140) and an unrelated actor are refused.
func TestActingResolverReturnsTheAdmissionsAttribution(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	user := func(name string) uuid.UUID {
		return createTestUser(t, ctx, pool, name+"-"+uuid.NewString()[:8], uuid.NewString()+"@example.test").UserID
	}
	delegator, delegate, admin, associate := user("delegator"), user("delegate"), user("admin"), user("associate")
	var organization uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH e AS (SELECT create_entity_with_profile('organization',platform_id(),NULL,'Acting organization',p_created_by=>'00000000-0000-0000-0000-00000000000b') AS id) INSERT INTO organization(id) SELECT id FROM e RETURNING id`).Scan(&organization))
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$3,'associate'),($1,$3,'admin'),($2,$3,'associate')`, admin, associate, organization)
	require.NoError(t, err)
	resolve := func(requester, effective uuid.UUID) (app.ActingIdentity, error) { // from the requester's own binding
		return app.ResolveActingIdentity(app.WithActor(ctx, app.ActorContext{Requester: requester, Effective: requester}), store, &effective)
	}
	identity, err := resolve(admin, organization)
	require.NoError(t, err)
	require.Equal(t, app.ActingIdentity{Requester: admin, Effective: organization}, identity)
	require.Equal(t, organization, identity.Attributed())
	grantActAs(t, pool, organization, admin, true, []string{}, nil, true)
	identity, err = resolve(admin, organization)
	require.NoError(t, err)
	require.False(t, identity.ViaGrant, "structural agency wins over a grant beside it")
	for _, refused := range [][2]uuid.UUID{{associate, organization}, {delegate, delegator}} {
		_, err = resolve(refused[0], refused[1])
		require.ErrorIs(t, err, domain.ErrForbidden)
	}
	for _, reveal := range []bool{true, false} {
		grantActAs(t, pool, delegator, delegate, true, []string{}, nil, reveal)
		identity, err = resolve(delegate, delegator)
		require.NoError(t, err)
		require.Equal(t, app.ActingIdentity{Requester: delegate, Effective: delegator, ViaGrant: true, RevealPerformer: reveal}, identity)
		require.Equal(t, map[bool]uuid.UUID{true: delegate, false: delegator}[reveal], identity.Attributed())
	}
}
