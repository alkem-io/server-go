package postgres_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type workerReplicationFixture struct {
	pool    *pgxpool.Pool
	store   *postgres.Store
	primary *storage.Local
	replica *storage.Local
	hash    [32]byte
	name    string
}

func workerNewReplicationFixture(t *testing.T, installSource bool) (workerReplicationFixture, context.Context) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor, err := store.ServiceActor(context.Background(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor})
	primary, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	replica, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES
		('primary','fs','unused'),('replica','fs','unused')`)
	require.NoError(t, err)
	data := []byte("prep1 replication worker bytes")
	hash := sha256.Sum256(data)
	name := postgres.BlobNameForTest(string(data))
	if installSource {
		stage, stageErr := primary.Stage(ctx)
		require.NoError(t, stageErr)
		_, stageErr = stage.Write(data)
		require.NoError(t, stageErr)
		require.NoError(t, primary.Put(ctx, name, stage))
		require.NoError(t, stage.Discard())
	}
	_, err = pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true)`, hash[:], name, len(data))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO blob_replica(content_hash,target,state) VALUES
		($1,'primary','present'),($1,'replica','pending')`, hash[:])
	require.NoError(t, err)
	return workerReplicationFixture{pool: pool, store: store, primary: primary, replica: replica, hash: hash, name: name}, ctx
}

func (f workerReplicationFixture) replicaState(ctx context.Context, t *testing.T) (string, int) {
	t.Helper()
	var state string
	var attempts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state,attempts FROM blob_replica WHERE content_hash=$1 AND target='replica'`, f.hash[:]).Scan(&state, &attempts))
	return state, attempts
}

func TestReplicationWorkerRetainsRetryableWorkForMissingTargetOrSource(t *testing.T) {
	t.Parallel()
	t.Run("missing target", func(t *testing.T) {
		f, ctx := workerNewReplicationFixture(t, true)
		worker := &app.FileReplicationService{Repository: f.store, Staging: f.primary, Targets: map[string]app.BlobStorage{"primary": f.primary}, Logger: zap.NewNop()}
		processed, err := worker.Replicate(ctx, 1)
		require.NoError(t, err)
		require.Zero(t, processed)
		state, attempts := f.replicaState(ctx, t)
		require.Equal(t, "failed", state)
		require.Zero(t, attempts, "no put started, so no attempt is used")
		_, err = f.replica.Open(ctx, f.name)
		require.Error(t, err)
	})
	t.Run("missing source object", func(t *testing.T) {
		f, ctx := workerNewReplicationFixture(t, false)
		worker := &app.FileReplicationService{Repository: f.store, Staging: f.primary, Targets: map[string]app.BlobStorage{"primary": f.primary, "replica": f.replica}, Logger: zap.NewNop()}
		processed, err := worker.Replicate(ctx, 1)
		require.NoError(t, err)
		require.Zero(t, processed)
		state, attempts := f.replicaState(ctx, t)
		require.Equal(t, "failed", state)
		require.Zero(t, attempts, "no put started, so no attempt is used")
	})
}

func TestPostgresWorkersPropagateCanceledQueries(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := store.ReplicaCandidates(ctx, app.ReplicaSelection{Limit: 1})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.ReplicateBlob(ctx, app.ReplicaCandidate{Target: "replica"}, func(context.Context, app.BlobReplication) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.CachedFileBlobs(ctx, []string{postgres.BlobNameForTest(t.Name())})
	require.ErrorIs(t, err, context.Canceled)
}
