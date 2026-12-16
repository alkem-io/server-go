package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestC3Step4RegistryRejectsInvalidStagingGrace(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	ctx := provisioningFixtureContext(t, NewStore(source, deploymentconfig.DefaultCorePolicy()))
	for _, tc := range []struct {
		name string
		raw  any
		code string
	}{
		{"missing", nil, "23514"},
		{"non_integer", "tomorrow", "22P02"},
		{"fraction", "1.5", "22P02"},
		{"zero", "0", "23514"},
		{"negative", "-1", "23514"},
		{"integer_overflow", "9223372037", "22003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := source.Write(ctx, source.TransactionBound(), func(ctx context.Context, view *pgscope.View) error {
				_, err := view.Exec(ctx, `UPDATE entity_type_config SET file_staging_grace_seconds=$1::text::integer WHERE entity_type='platform'`, tc.raw)
				return err
			})
			var rejected *pgconn.PgError
			require.ErrorAs(t, err, &rejected)
			require.Equal(t, tc.code, rejected.Code)
		})
		loaded, err := LoadRegistry(ctx, source, kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(source, deploymentconfig.DefaultCorePolicy())))
		require.NoError(t, err)
		require.Positive(t, loaded.FileStagingGrace, "a refused declaration leaves the registry usable")
	}
}

func TestC3Step4StartupCancellationAtOutboxReadReturnsNoRegistry(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracer := &c3Step4CancelQuery{needle: "-- name: LoadRegistryOutboxKinds", cancel: cancel}
	configuration := base.Config().Copy()
	configuration.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	loaded, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.True(t, tracer.fired.Load(), "the mirrored tables and schemas must load before cancellation")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "registry: load outbox kinds")
	require.Equal(t, RegistryData{}, loaded)
	require.Zero(t, pool.Stat().AcquiredConns())
	require.NoError(t, pool.Ping(t.Context()))
}
