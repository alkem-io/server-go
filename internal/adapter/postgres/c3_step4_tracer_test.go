package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestC3Step4TracerCountsEmptyDriverQueriesAsDomainStatements(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	configuration := base.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	for _, statement := range []string{"", " \n\t "} {
		stats := &app.SQLStats{}
		ctx := app.WithSQLStats(t.Context(), stats)
		tag, err := pool.Exec(ctx, statement)
		require.NoError(t, err)
		require.Empty(t, tag.String(), "PostgreSQL must return an actual empty-query response")
		queries, _ := stats.Snapshot()
		require.Equal(t, 1, queries)
		require.Zero(t, stats.Controls(), "empty statements must not hide in the transaction-control budget")
	}
}
