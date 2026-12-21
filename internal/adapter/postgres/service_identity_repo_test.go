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

func TestServiceActorRespectsStatusAndBoundTransaction(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	var declared uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE handle='core'`).Scan(&declared))
	id, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.Equal(t, declared, id)
	require.NotEqual(t, uuid.Nil, id)

	{
		acting := app.WithActor(ctx, app.ActorContext{Requester: declared, Effective: declared})
		tx := beginFixtureView(t, acting, pool)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(acting, `UPDATE agent SET status='disabled' WHERE id=(SELECT id FROM entity WHERE handle='core')`)
		require.NoError(t, err)
		bound := store.BindView(tx.View)
		id, err = bound.ServiceActor(acting, "core")
		require.ErrorIs(t, err, domain.ErrInvalid)
		require.Equal(t, uuid.Nil, id)
		id, err = store.ServiceActor(ctx, "core")
		require.NoError(t, err)
		require.Equal(t, declared, id)
		require.NoError(t, tx.Rollback(ctx))
		_, err = bound.ServiceActor(acting, "core")
		require.Error(t, err)
	}
	acting := app.WithActor(ctx, app.ActorContext{Requester: declared, Effective: declared})
	fixture := beginFixtureView(t, acting, pool)
	_, err = fixture.Exec(acting, `SELECT create_user_graph('service-port-human','service-port-human@example.test','Service','Human','Service Human')`)
	require.NoError(t, err)
	require.NoError(t, fixture.Commit(acting))
	for _, handle := range []string{"missing-service", "service-port-human"} {
		id, err = store.ServiceActor(ctx, handle)
		require.ErrorIs(t, err, domain.ErrInvalid)
		require.Equal(t, uuid.Nil, id)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	id, err = store.ServiceActor(cancelled, "core")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, uuid.Nil, id)
}
