package postgres_test

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

func faultCredential(ctx context.Context, t *testing.T, admin *pgxpool.Pool) (*postgres.Store, string) {
	t.Helper()
	role := "test_role_" + uuid.New().String()
	password := uuid.NewString()
	var creation string
	require.NoError(t, admin.QueryRow(ctx, `SELECT format('CREATE ROLE %I LOGIN PASSWORD %L',$1::text,$2::text)`, role, password).Scan(&creation))
	_, err := admin.Exec(ctx, creation)
	require.NoError(t, err)
	quoted := pgx.Identifier{role}.Sanitize()
	var pool *pgxpool.Pool
	t.Cleanup(func() {
		if pool != nil {
			pool.Close()
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP OWNED BY "+quoted)
		require.NoError(t, err)
		_, err = admin.Exec(cleanup, "DROP ROLE "+quoted)
		require.NoError(t, err)
	})
	_, err = admin.Exec(ctx, "GRANT USAGE ON SCHEMA public TO "+quoted)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "GRANT ALL ON ALL TABLES IN SCHEMA public TO "+quoted)
	require.NoError(t, err)
	configuration := admin.Config().Copy()
	configuration.ConnConfig.User, configuration.ConnConfig.Password = role, password
	pool, err = pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	var actual string
	require.NoError(t, pool.QueryRow(ctx, `SELECT current_user`).Scan(&actual))
	require.Equal(t, role, actual)
	testkit.RequireSchema(t, ctx, pool)
	return postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), quoted
}

func faultPermission(t *testing.T, err error) {
	t.Helper()
	var refusal *pgconn.PgError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "42501", refusal.Code)
}

func faultReplica(ctx context.Context, t *testing.T, f preparedStageFixture) *storage.Local {
	t.Helper()
	_, err := f.pool.Exec(ctx, `UPDATE blob SET committed=true WHERE content_hash=$1`, f.hash[:])
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE blob_replica SET state='present' WHERE content_hash=$1`, f.hash[:])
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('replica','fs','local')`)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO blob_replica(content_hash,target) VALUES($1,'replica')`, f.hash[:])
	require.NoError(t, err)
	replica, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	return replica
}

func faultState(ctx context.Context, t *testing.T, f preparedStageFixture, target, want string) {
	t.Helper()
	var state string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state FROM blob_replica WHERE content_hash=$1 AND target=$2`, f.hash[:], target).Scan(&state))
	require.Equal(t, want, state)
}

func TestReplicaRetriesPermissionRefusals(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"cannot start work", "cannot acknowledge bytes"} {
		t.Run(fault, func(t *testing.T) {
			f, ctx := newPreparedStage(t.Context(), t)
			replica := faultReplica(ctx, t, f)
			repository, role := faultCredential(ctx, t, f.pool)
			_, err := f.pool.Exec(ctx, "REVOKE UPDATE ON blob_replica FROM "+role)
			require.NoError(t, err)
			if fault == "cannot acknowledge bytes" {
				// The start records its attempt before the copy; only the acknowledgement is refused.
				_, err = f.pool.Exec(ctx, "GRANT UPDATE(attempts,updated_at) ON blob_replica TO "+role)
				require.NoError(t, err)
			}
			release := func(ctx context.Context) {
				_, err := f.pool.Exec(ctx, "GRANT UPDATE ON blob_replica TO "+role)
				require.NoError(t, err)
			}
			service := &app.FileReplicationService{Repository: repository, Staging: f.primary, Targets: map[string]app.BlobStorage{"primary": f.primary, "replica": replica}, Logger: zap.NewNop()}
			copied, err := service.Replicate(ctx, 10)
			require.Zero(t, copied)
			faultPermission(t, err)
			faultState(ctx, t, f, "replica", "pending")
			reader, openErr := replica.Open(ctx, f.name)
			if fault == "cannot acknowledge bytes" {
				require.NoError(t, openErr)
				actual, readErr := io.ReadAll(reader)
				require.NoError(t, readErr)
				require.NoError(t, reader.Close())
				require.Equal(t, "abandoned prepared bytes", string(actual))
			} else {
				require.ErrorIs(t, openErr, os.ErrNotExist)
			}
			release(ctx)
			if fault == "cannot acknowledge bytes" {
				var attempts int32
				require.NoError(t, f.pool.QueryRow(ctx, `SELECT attempts FROM blob_replica WHERE content_hash=$1 AND target='replica'`, f.hash[:]).Scan(&attempts))
				require.Equal(t, int32(1), attempts, "the started put used its attempt")
				_, err = f.pool.Exec(ctx, `UPDATE blob_replica SET updated_at=now()-interval '3 minutes' WHERE content_hash=$1`, f.hash[:])
				require.NoError(t, err, "past the first backoff")
			}
			copied, err = service.Replicate(ctx, 10)
			require.NoError(t, err)
			require.Equal(t, 1, copied)
			faultState(ctx, t, f, "replica", "present")
		})
	}
}

func TestStorageTargetStartupUsesEnabledRowsAndRefusesOutage(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	_, err := pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint,bucket,priority,enabled) VALUES
 ('local','fs','/var/lib/files',NULL,1,true),('archive','s3','https://s3.example.test','archive-bucket',2,true),('disabled','fs','/disabled',NULL,0,false)`)
	require.NoError(t, err)
	configuration := pool.Config().Copy()
	connection, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(connection.Close)
	store := postgres.NewStore(pgscope.New(connection), deploymentconfig.DefaultCorePolicy())
	targets, err := store.FileStorageTargets(ctx)
	require.NoError(t, err)
	require.Equal(t, []app.FileStorageTarget{{Name: "local", Kind: "fs", Endpoint: "/var/lib/files"}, {Name: "archive", Kind: "s3", Endpoint: "https://s3.example.test", Bucket: "archive-bucket"}}, targets)
	connection.Close()
	targets, err = store.FileStorageTargets(ctx)
	require.Error(t, err)
	require.Empty(t, targets, "an unavailable declaration store must not become a successful empty configuration")
}
