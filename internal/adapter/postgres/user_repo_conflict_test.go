package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestUserBindingLookupAndRetirement(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	lookups := NewIdentityLookups(pgscope.NewIdentityQueries(store.source), store)
	ctx := provisioningFixtureContext(t, store)
	providerID := uuid.New()
	actor := &user.User{Email: "binding-lookup@example.test", FirstName: "Binding", LastName: "Lookup", KratosIdentityID: &providerID}
	_, err := testkit.SeedUserGraph(ctx, pool, actor, "Binding Lookup")
	require.NoError(t, err)
	for _, lookup := range []func(context.Context) (*user.User, error){
		func(ctx context.Context) (*user.User, error) { return lookups.FindByEmail(ctx, actor.Email) },
		func(ctx context.Context) (*user.User, error) { return lookups.FindByKratosID(ctx, providerID) },
	} {
		found, lookupErr := lookup(ctx)
		require.NoError(t, lookupErr)
		require.Equal(t, &providerID, found.KratosIdentityID)
	}
	setState := func(state string) {
		fixture := beginFixtureView(t, ctx, pool)
		_, err = fixture.Exec(ctx, `UPDATE identity_binding SET state=$2,deleted_at=CASE WHEN $2='deleted' THEN transaction_timestamp() ELSE NULL END WHERE actor_id=$1`, actor.ID, state)
		require.NoError(t, err)
		require.NoError(t, fixture.Commit(ctx))
	}
	setState("unconfirmed")
	found, err := lookups.FindByKratosID(ctx, providerID)
	require.NoError(t, err)
	require.Equal(t, actor.ID, found.ID)
	setState("deleted")
	_, err = lookups.FindByKratosID(ctx, providerID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	found, err = lookups.FindByEmail(ctx, actor.Email)
	require.NoError(t, err)
	require.Nil(t, found.KratosIdentityID)
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM identity_binding WHERE actor_id=$1 AND state='deleted'", actor.ID).Scan(&count))
	require.Equal(t, 1, count)
}

func provisioningFixtureContext(t *testing.T, store *Store) context.Context {
	t.Helper()
	ctx := context.Background()
	actor, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, actor)
	return app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
}
