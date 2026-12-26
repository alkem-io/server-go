package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A viewer already holding both parent locks must not block maintenance. The
// old CREATE TABLE PARTITION OF path waits for ACCESS EXCLUSIVE and times out.
func TestPartitionMaintenancePreservesReadersAndIdentity(t *testing.T) {
	// Serial: it writes to the database DATABASE_URL names, which every package shares.
	pool := transactionPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	parents := []string{"identity_probe_" + uuid.NewString()[:8], "notification_probe_" + uuid.NewString()[:8]}
	for _, parent := range parents {
		_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s (row_id bigint GENERATED ALWAYS AS IDENTITY, created_at timestamptz NOT NULL, payload text, PRIMARY KEY(created_at,row_id)) PARTITION BY RANGE(created_at); CREATE TABLE %s_default PARTITION OF %s DEFAULT; INSERT INTO %s(created_at,payload) VALUES(now(),'retained')`, parent, parent, parent, parent))
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(context.Background(), "DROP TABLE "+parent+" CASCADE")
			require.NoError(t, err)
		})
	}
	reader, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Rollback(context.Background()) })
	for _, parent := range parents {
		_, err = reader.Exec(ctx, "SELECT 1 FROM ONLY "+parent)
		require.NoError(t, err)
	}
	// Each parent commits before the next begins.
	for _, parent := range parents {
		writer, err := pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = writer.Rollback(context.Background()) })
		_, err = writer.Exec(ctx, "SET LOCAL statement_timeout='2s'")
		require.NoError(t, err)
		var created int
		require.NoError(t, writer.QueryRow(ctx, "SELECT ensure_partitions($1,0)", parent).Scan(&created))
		require.Equal(t, 1, created)
		var exclusive bool
		require.NoError(t, writer.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid() AND relation=$1::regclass AND mode='AccessExclusiveLock')`, parent).Scan(&exclusive))
		require.False(t, exclusive, "maintenance must not exclusively lock the live parent")
		require.NoError(t, writer.Commit(ctx))
		var id int64
		var payload string
		require.NoError(t, reader.QueryRow(ctx, "SELECT row_id,payload FROM "+parent).Scan(&id, &payload))
		require.EqualValues(t, 1, id)
		require.Equal(t, "retained", payload)
		require.NoError(t, pool.QueryRow(ctx, "SELECT ensure_partitions($1,0)", parent).Scan(&created))
		require.Zero(t, created)
		// Parent-generated identities continue after moved rows.
		require.NoError(t, pool.QueryRow(ctx, "INSERT INTO "+parent+"(created_at,payload) VALUES(now(),'new') RETURNING row_id").Scan(&id))
		require.EqualValues(t, 2, id)
	}
	require.NoError(t, reader.Commit(ctx))
}

// activity is one table (S25-ACTIVITY-ONE-TABLE): the sweeper maintains notification's partitions only. A busy job is
// deferred to the next tick without claiming completion, and nothing it does partitions activity.
func TestSweeperMaintainsOnlyNotificationPartitions(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(sweeperServiceContext(t, pool), 15*time.Second)
	defer cancel()
	state := func() (activity string, activityChildren, notificationPartitions int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT relkind::text FROM pg_class WHERE oid='activity'::regclass),
 (SELECT count(*) FROM pg_inherits WHERE inhparent='activity'::regclass),
 (SELECT count(*) FROM pg_inherits WHERE inhparent='notification'::regclass)`).Scan(&activity, &activityChildren, &notificationPartitions))
		return activity, activityChildren, notificationPartitions
	}
	blocker, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(ctx, "LOCK TABLE notification_default IN ACCESS SHARE MODE")
	require.NoError(t, err)
	core, logs := observer.New(zap.WarnLevel)
	sweeper := NewSweeper(NewStore(pgscope.New(pool), config.DefaultCorePolicy()), zap.New(core))
	require.ErrorIs(t, sweeper.Run(ctx), app.ErrPartitionMaintenanceDeferred)
	entries := logs.FilterMessage("partition maintenance deferred").All()
	require.Len(t, entries, 1)
	require.Equal(t, "sweeper:notification-partitions", entries[0].ContextMap()["job"])
	activity, children, notifications := state()
	require.Equal(t, "r", activity, "activity is one table")
	require.Zero(t, children)
	require.Equal(t, 1, notifications, "deferred notification maintenance must not claim completion")
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, sweeper.Run(ctx), "the next tick retries the deferred job")
	activity, children, notifications = state()
	require.Equal(t, "r", activity)
	require.Zero(t, children)
	require.Equal(t, 5, notifications) // four months plus the default
}

func TestPartitionStartupReadinessAndFailure(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	sweeper := NewSweeper(NewStore(pgscope.New(pool), config.DefaultCorePolicy()), zap.NewNop())
	require.NoError(t, sweeper.EnsurePartitions(ctx))
	require.NoError(t, sweeper.EnsurePartitions(ctx))
	var ready, activityMonth bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('notification_'||to_char(now()+interval '3 months','YYYY_MM')) IS NOT NULL,
 to_regclass('activity_'||to_char(now(),'YYYY_MM')) IS NOT NULL`).Scan(&ready, &activityMonth))
	require.True(t, ready)
	require.False(t, activityMonth, "activity takes no monthly partition")
	// Cancelling startup is an error, never successful readiness.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorContains(t, sweeper.EnsurePartitions(cancelled), "prepare notification partitions")
	// A failing maintenance prevents startup readiness.
	_, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION ensure_partitions(p_table text,p_months_ahead integer) RETURNS integer LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'maintenance unavailable'; END $$`)
	require.NoError(t, err)
	require.ErrorContains(t, sweeper.EnsurePartitions(ctx), "prepare notification partitions")
}
