package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The directory reads the agents of a decided span once as a set, never once per candidate, and not at all for a span of
// users or organizations, which have no agent. Running the statement here also puts it under the package-wide plan guard
// with its forced generic plan.
func TestDirectoryActorsReadAgentsOncePerSpanAndNotForUsers(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, account := modelUser(t, pool)
	for range 11 {
		modelUser(t, pool)
	}
	for range 7 {
		_, err := pool.Exec(t.Context(), `SELECT create_agent_graph($1,NULL,'Directory VC '||gen_random_uuid(),'generic','{}','none',p_created_by=>$2)`, account, viewer)
		require.NoError(t, err)
	}
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: viewer, Effective: viewer})
	require.NoError(t, store.WithReadTransactionOptions(ctx, pgx.TxOptions{}, func(ctx context.Context, b *BoundStore) error {
		agentReads := func() (n int64) {
			require.NoError(t, b.db.QueryRow(ctx, `SELECT COALESCE(sum(seq_scan+COALESCE(idx_scan,0)),0)::bigint
 FROM pg_stat_xact_user_tables WHERE relname='agent'`).Scan(&n))
			return n
		}
		before := agentReads()
		allowed, page, err := b.DirectoryActors(ctx, app.DirectoryQuery{Types: []string{"user"}, Limit: 5})
		require.NoError(t, err)
		require.True(t, allowed)
		require.Len(t, page, 5)
		require.Zero(t, agentReads()-before, "a page of users never touches the agent table")

		before = agentReads()
		allowed, page, err = b.DirectoryActors(ctx, app.DirectoryQuery{Types: []string{"virtual_contributor"}, Limit: 5})
		require.NoError(t, err)
		require.True(t, allowed)
		require.Len(t, page, 5)
		require.EqualValues(t, 1, agentReads()-before, "five virtual contributors, one read of their agents")
		return nil
	}))
}
