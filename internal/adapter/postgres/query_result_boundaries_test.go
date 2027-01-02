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
	"github.com/alkem-io/server-go/internal/testkit"
)

func queryBoundaryStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	actor := createTestUser(t, t.Context(), pool, "query-boundary-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})
	return NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), ctx
}

func TestActorAdminEmptyKindsRetainsAdmission(t *testing.T) {
	t.Parallel()
	store, ctx := queryBoundaryStore(t)
	rows, _, _, err := store.ListActorsAdmin(ctx, app.ActorAdminFilter{Types: []app.AuthorizationEntityType{}}, 1, nil)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestActorAdminUnfilteredPage(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	operator := createTestUser(t, ctx, pool, "actor-admin-operator", uuid.NewString()+"@example.test")
	createTestUser(t, ctx, pool, "actor-admin-member", uuid.NewString()+"@example.test")
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, operator.UserID)
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: operator.UserID, Effective: operator.UserID})
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	rows, hasNext, total, err := store.ListActorsAdmin(ctx, app.ActorAdminFilter{Types: []app.AuthorizationEntityType{"user"}, Total: true}, 1, nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, hasNext, "two users: the page of one has a next page")
	require.GreaterOrEqual(t, total, 2)
}

func TestPostWriteMissingTargetIsNotFound(t *testing.T) {
	t.Parallel()
	store, ctx := queryBoundaryStore(t)
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		state, err := tx.Posts().State(ctx, app.ActorFrom(ctx).Effective, uuid.New())
		require.ErrorIs(t, err, domain.ErrNotFound)
		require.Nil(t, state)
		return nil
	}))
}
