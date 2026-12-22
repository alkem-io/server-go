package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestActingIdentityUsesTheCanonicalRelationshipAndRechecksRevocation(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	requester := createTestUser(t, ctx, pool, "acting-"+uuid.NewString(), uuid.NewString()+"@example.test")
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	unbound := ctx
	ctx = app.WithActor(ctx, app.ActorContext{Requester: requester.UserID, Effective: requester.UserID})
	identity, err := app.ResolveActingIdentity(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, app.ActingIdentity{Requester: requester.UserID, Effective: requester.UserID}, identity)
	var organization uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH e AS (SELECT create_entity_with_profile('organization',platform_id(),NULL,'Acting organization',p_created_by=>'00000000-0000-0000-0000-00000000000b') AS id) INSERT INTO organization(id) SELECT id FROM e RETURNING id`).Scan(&organization))
	_, err = app.ResolveActingIdentity(ctx, store, &organization)
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT $1,$2,r.role FROM (VALUES('associate'::public.authz_credential_role),('admin'::public.authz_credential_role)) r(role)`, requester.UserID, organization)
	require.NoError(t, err)
	identity, err = app.ResolveActingIdentity(ctx, store, &organization)
	require.NoError(t, err)
	require.Equal(t, app.ActingIdentity{Requester: requester.UserID, Effective: organization}, identity)
	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, requester.UserID, organization)
	require.NoError(t, err)
	_, err = app.ResolveActingIdentity(ctx, store, &organization)
	require.ErrorIs(t, err, domain.ErrForbidden)
	missing := uuid.New()
	identity, err = app.ResolveActingIdentity(ctx, store, &missing) // unknown answers as not permitted (no 500, no disclosure)
	require.ErrorIs(t, err, domain.ErrForbidden)
	var state *pgconn.PgError
	require.ErrorAs(t, err, &state)
	require.Equal(t, "AKZ01", state.Code)
	require.Equal(t, app.ActingIdentity{}, identity)
	zero := uuid.Nil
	_, err = app.ResolveActingIdentity(ctx, store, &zero)
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = app.ResolveActingIdentity(unbound, store, &organization) // no authenticated requester
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = app.ResolveActingIdentity(app.WithActor(unbound, app.ActorContext{Anonymous: true}), store, nil)
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = app.ResolveActingIdentity(app.WithActor(unbound, app.ActorContext{Requester: requester.UserID, Effective: organization}), store, nil)
	require.ErrorIs(t, err, app.ErrActorUnbound, "admission starts only from the request's own binding")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = app.ResolveActingIdentity(canceled, store, nil)
	require.ErrorIs(t, err, context.Canceled)
}
