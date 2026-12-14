package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The admin listing joins the specialization tables of the kinds it lists (user, organization, agent). A kind that
// declares itself listable with another specialization table would list without its own columns, so the registry and the
// query are pinned to each other here.
func TestEveryListableActorKindHasATableTheListingJoins(t *testing.T) {
	t.Parallel()
	cfg, err := testkit.PoolConfig(t)
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := pgscope.New(pool)
	store := NewStore(source, config.DefaultCorePolicy())
	registry, err := LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	listable, err := store.ListableActorKinds(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, listable, "the registry declares which actor kinds the directory lists")
	joined := map[string]bool{"user": true, "organization": true, "agent": true}
	for kind, privilege := range listable {
		var table *string
		require.NoError(t, pool.QueryRow(context.Background(), `SELECT specialization_table FROM entity_type_config WHERE entity_type=$1`, kind).Scan(&table))
		require.NotNil(t, table, kind)
		require.True(t, joined[*table], "%s lists through specialization table %q, which the listing query does not join", kind, *table)
		require.NotEmpty(t, privilege, kind)
	}
}
