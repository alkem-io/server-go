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
	parents := []string{"activity_probe_" + uuid.NewString()[:8], "notification_probe_" + uuid.NewString()[:8]}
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
	// Each parent commits before the next begins; the sweeper uses this order.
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

func TestSweeperCommitsActivityBeforeNotificationMaintenance(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(sweeperServiceContext(t, pool), 15*time.Second)
	defer cancel()
	blocker, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(ctx, "LOCK TABLE notification_default IN ACCESS SHARE MODE")
	require.NoError(t, err)
	sweeper := NewSweeper(NewStore(pgscope.New(pool), config.DefaultCorePolicy()), zap.NewNop())
	require.ErrorIs(t, sweeper.Run(ctx), app.ErrPartitionMaintenanceDeferred)
	var activityPartitions, notificationPartitions int
	require.NoError(t, blocker.QueryRow(ctx, `SELECT count(*) FROM pg_inherits WHERE inhparent='activity'::regclass`).Scan(&activityPartitions))
	require.NoError(t, blocker.QueryRow(ctx, `SELECT count(*) FROM pg_inherits WHERE inhparent='notification'::regclass`).Scan(&notificationPartitions))
	require.Equal(t, 5, activityPartitions, "activity committed before notification's lock wait timed out")
	require.Equal(t, 1, notificationPartitions, "deferred notification maintenance must not claim completion")
	// The blocker remains held: activity's committed state proves its job's
	// transaction and locks ended before notification could finish.
	_, err = blocker.Exec(ctx, "LOCK TABLE ONLY activity IN ACCESS EXCLUSIVE MODE NOWAIT")
	require.NoError(t, err, "notification maintenance retained activity locks")
	var count int
	require.NoError(t, blocker.QueryRow(ctx, "SELECT count(*) FROM activity").Scan(&count))
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, sweeper.Run(ctx))

	var partitions int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_inherits WHERE inhparent IN ('activity'::regclass,'notification'::regclass)`).Scan(&partitions))
	require.Equal(t, 10, partitions) // four months plus each default
}

func TestPartitionStartupReadinessAndFailure(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	sweeper := NewSweeper(NewStore(pgscope.New(pool), config.DefaultCorePolicy()), zap.NewNop())
	require.NoError(t, sweeper.EnsurePartitions(ctx))
	require.NoError(t, sweeper.EnsurePartitions(ctx))
	var ready bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('activity_'||to_char(now()+interval '3 months','YYYY_MM')) IS NOT NULL AND to_regclass('notification_'||to_char(now()+interval '3 months','YYYY_MM')) IS NOT NULL`).Scan(&ready))
	require.True(t, ready)
	// Cancelling startup is an error, never successful readiness.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorContains(t, sweeper.EnsurePartitions(cancelled), "prepare activity partitions")
	// Failure after activity succeeded must also prevent startup readiness.
	_, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION ensure_partitions(p_table text,p_months_ahead integer) RETURNS integer LANGUAGE plpgsql AS $$ BEGIN IF p_table='notification' THEN RAISE EXCEPTION 'maintenance unavailable'; END IF; RETURN 0; END $$`)
	require.NoError(t, err)
	require.ErrorContains(t, sweeper.EnsurePartitions(ctx), "prepare notification partitions")
}

// ATTACH copies activity's FK and needs a lock on entity even with an empty default.
// A writer must not deadlock with that job or prevent later jobs from running.
func TestPeriodicPartitionLockTimeoutDefersOnlyBusyJob(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(sweeperServiceContext(t, pool), 10*time.Second)
	defer cancel()
	blocker, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(ctx, "LOCK TABLE entity IN ROW EXCLUSIVE MODE")
	require.NoError(t, err)
	core, logs := observer.New(zap.WarnLevel)
	sweeper := NewSweeper(NewStore(pgscope.New(pool), config.DefaultCorePolicy()), zap.New(core))
	require.ErrorIs(t, sweeper.Run(ctx), app.ErrPartitionMaintenanceDeferred)
	entries := logs.FilterMessage("partition maintenance deferred").All()
	require.Len(t, entries, 1)
	require.Equal(t, "sweeper:activity-partitions", entries[0].ContextMap()["job"])
	var activityReady, notificationReady bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('activity_'||to_char(now(),'YYYY_MM')) IS NOT NULL, to_regclass('notification_'||to_char(now(),'YYYY_MM')) IS NOT NULL`).Scan(&activityReady, &notificationReady))
	require.False(t, activityReady, "timed-out transaction must roll back its standalone table")
	require.True(t, notificationReady, "later partition job must still run")
	// The writer can read activity after maintenance gave up its conflicting default lock.
	_, err = blocker.Exec(ctx, "SELECT count(*) FROM activity")
	require.NoError(t, err)
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, sweeper.Run(ctx))
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('activity_'||to_char(now(),'YYYY_MM')) IS NOT NULL`).Scan(&activityReady))
	require.True(t, activityReady, "next tick must retry the deferred job")
}
