package postgres_test

import (
	"context"
	"crypto/sha256"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type preparedStageFixture struct {
	pool    *pgxpool.Pool
	store   *postgres.Store
	primary *storage.Local
	hash    [32]byte
	name    string
}

func newPreparedStage(ctx context.Context, t *testing.T) (preparedStageFixture, context.Context) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	primary, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('primary','fs','unused')`)
	require.NoError(t, err)
	data := "abandoned prepared bytes"
	hash := sha256.Sum256([]byte(data))
	name := postgres.BlobNameForTest(data)
	stage, err := primary.Stage(ctx)
	require.NoError(t, err)
	_, err = io.WriteString(stage, data)
	require.NoError(t, err)
	require.NoError(t, primary.Put(ctx, name, stage))
	require.NoError(t, stage.Discard())
	_, err = pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,created_at) VALUES($1,$2,$3,now()-interval '25 hours')`, hash[:], name, len(data))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO blob_replica(content_hash,target) VALUES($1,'primary')`, hash[:])
	require.NoError(t, err)
	return preparedStageFixture{pool: pool, store: store, primary: primary, hash: hash, name: name}, ctx
}
