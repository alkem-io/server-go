package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestNativeWorldReadableAnnotatesOnlyRequestedRooms(t *testing.T) {
	t.Parallel()
	fixture, ctx := newActorFactsFixture(t)
	actor := fixture.actors[0]
	viewer := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	store := NewStore(pgscope.New(fixture.pool), deploymentconfig.DefaultCorePolicy())

	var forum uuid.UUID
	require.NoError(t, fixture.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum'`).Scan(&forum))
	missing := uuid.New()
	readable, err := store.WorldReadable(viewer, []uuid.UUID{missing, forum, forum})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]bool{forum: true, missing: false}, readable)

	readable, err = store.WorldReadable(viewer, []uuid.UUID{})
	require.NoError(t, err)
	require.NotNil(t, readable)
	require.Empty(t, readable)

	_, err = store.WorldReadable(viewer, nil)
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = store.WorldReadable(ctx, []uuid.UUID{})
	require.Error(t, err, "an empty selection still requires a bound viewer")
}
