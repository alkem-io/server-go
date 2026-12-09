package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The sync snapshot is C1's bounded read path: one READ ONLY REPEATABLE READ transaction under the request's acting
// pair, so nothing read inside it can write.
func TestNativeSnapshotReadersUseReadOnlyRepeatableRead(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	room, _, reader := modelRoom(t, pool)
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: reader, Effective: reader})
	var bound *Store
	snaps := NativeSyncSnapshots{Store: NewStore(pgscope.New(pool), config.DefaultCorePolicy()), Readers: func(st *Store) app.SyncReaders {
		bound = st
		return app.SyncReaders{}
	}}
	require.NoError(t, snaps.Snapshot(ctx, func(ctx context.Context, _ app.SyncReaders) error {
		require.NotNil(t, bound.view, "the readers' store is bound to the snapshot transaction")
		_, err := bound.NativeHierarchy().ProjectedDescendants(ctx, []uuid.UUID{room})
		require.NoError(t, err, "a reader reads inside the snapshot under the same acting pair")
		var isolation, readOnly string
		require.NoError(t, bound.view.QueryRow(ctx, `SHOW transaction_isolation`).Scan(&isolation))
		require.NoError(t, bound.view.QueryRow(ctx, `SHOW transaction_read_only`).Scan(&readOnly))
		assert.Equal(t, "repeatable read", isolation)
		assert.Equal(t, "on", readOnly)
		_, err = bound.view.Exec(ctx, `SAVEPOINT write_probe`)
		require.NoError(t, err)
		_, err = bound.view.Exec(ctx, `CREATE TEMP TABLE native_sync_write_probe(x int)`)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "25006", pgErr.Code, "read_only_sql_transaction: no write inside the snapshot")
		_, err = bound.view.Exec(ctx, `ROLLBACK TO SAVEPOINT write_probe`)
		return err
	}))
}

// An aborted request snapshot fails its reads and cannot complete successfully.
func TestNativeSyncReadersFailClosedInsideAnAbortedSnapshot(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	room, _, reader := modelRoom(t, pool)
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: reader, Effective: reader})
	var bound *Store
	snaps := NativeSyncSnapshots{Store: NewStore(pgscope.New(pool), config.DefaultCorePolicy()), Readers: func(st *Store) app.SyncReaders {
		bound = st
		return app.SyncReaders{}
	}}
	err := snaps.Snapshot(ctx, func(ctx context.Context, _ app.SyncReaders) error {
		_, err := bound.view.Exec(ctx, `SELECT 1/0`)
		require.Error(t, err, "the snapshot transaction is now aborted")
		rooms := []uuid.UUID{room}
		_, err = bound.NativeHierarchy().ProjectedDescendants(ctx, rooms)
		assert.Error(t, err)
		return nil
	})
	require.Error(t, err, "an aborted snapshot never commits as a successful read")
}

func TestSessionDeviceIdleUsesDeploymentConfig(t *testing.T) {
	deployment := config.DefaultCorePolicy()
	deployment.Matrix.Session.DeviceIdle = time.Hour
	store := NewStore(&pgscope.Source{}, deployment)
	idle, err := store.SessionDeviceIdle(t.Context())
	require.NoError(t, err)
	assert.Equal(t, time.Hour, idle)
}
