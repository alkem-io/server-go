package postgres

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type sweepFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	store *Store
	owner uuid.UUID
	core  uuid.UUID
	blobs [][]byte
}

func sweeperServiceContext(t *testing.T, pool *pgxpool.Pool) context.Context {
	t.Helper()
	service, err := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()).ServiceActor(context.Background(), "core")
	require.NoError(t, err)
	return app.WithActor(context.Background(), app.ActorContext{Requester: service, Effective: service})
}

func sweepSetup(t *testing.T, ctx context.Context) (*sweepFixture, context.Context) {
	t.Helper()
	f := &sweepFixture{t: t, pool: testkit.RegistryDatabase(t)}
	f.store = NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	handle := "sweep-" + uuid.NewString()
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Sweep','Test','Sweep')->>'user_id')::uuid`, handle, handle+"@example.test").Scan(&f.owner)
	}))
	var err error
	f.core, err = f.store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	return f, app.WithActor(ctx, app.ActorContext{Requester: f.core, Effective: f.core})
}
func (f *sweepFixture) exec(ctx context.Context, sql string, args ...any) {
	f.t.Helper()
	require.NoError(f.t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}))
}
func (f *sweepFixture) exists(ctx context.Context, table string, id uuid.UUID) {
	f.t.Helper()
	var got bool
	require.NoError(f.t, f.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE id=$1)", id).Scan(&got))
	require.True(f.t, got)
}
func (f *sweepFixture) run(ctx context.Context) {
	f.t.Helper()
	ctx = app.WithActor(ctx, app.ActorContext{Requester: f.core, Effective: f.core})
	require.NoError(f.t, NewSweeper(f.store, zap.NewNop()).Run(ctx))
}
func (f *sweepFixture) file(ctx context.Context) uuid.UUID {
	f.t.Helper()
	label := uuid.NewString()
	hash := sha256.Sum256([]byte(label))
	f.blobs = append(f.blobs, hash[:])
	var id uuid.UUID
	require.NoError(f.t, f.pool.QueryRow(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES ($1,$3,10,true) RETURNING content_hash) INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,created_at,touched_at,content_metadata) SELECT $2,content_hash,'text/plain',10,'x',$2,now()-interval '2 days',now()-interval '2 days','{"format":"text/plain","format_version":1}' FROM b RETURNING id`, hash[:], f.owner, BlobNameForTest(label)).Scan(&id))
	return id
}
func TestSweeperRetainsFilesAndEnsuresPartitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, ctx := sweepSetup(t, ctx)
	orphan, touched := f.file(ctx), f.file(ctx)
	f.exec(ctx, "UPDATE file SET touched_at=now() WHERE id=$1", touched)
	f.run(ctx)
	f.exists(ctx, "file", orphan)
	f.exists(ctx, "file", touched)
	var partitions bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT to_regclass('notification_'||to_char(now()+interval '3 months','YYYY_MM')) IS NOT NULL`).Scan(&partitions))
	require.True(t, partitions)
}

func TestSweeperRetainsNeverReferencedFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, ctx := sweepSetup(t, ctx)
	staged := f.file(ctx)
	f.run(ctx)
	f.exists(ctx, "file", staged)
}
