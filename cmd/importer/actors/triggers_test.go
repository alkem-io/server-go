package actors

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/classify"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// The one-time import suspends the destination bucket trigger during its bulk load and restores it before commit.
func TestImportDisablesGuardTriggersOnlyWhileFamiliesWrite(t *testing.T) {
	source, target := testkit.EmptyDatabase(t), testkit.EmptyDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, migrations.Up(ctx, target))
	const disabled = `SELECT count(*) FILTER (WHERE t.tgenabled='D'),count(*) FILTER (WHERE t.tgname='link_z_file_bucket' AND t.tgenabled='D')
 FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid WHERE NOT t.tgisinternal`
	var during, bucketDuring int
	family := func(ctx context.Context, _, write pgx.Tx, _ Report) error {
		return write.QueryRow(ctx, disabled).Scan(&during, &bucketDuring)
	}
	require.NoError(t, executeImport(t.Context(), source, target, nil, Report{}, classify.Result{},
		filepath.Join(t.TempDir(), "receipt.json"), time.Now(), []Family{family}, io.Discard, false))
	require.Positive(t, during)
	require.Equal(t, 1, bucketDuring)
	var after, bucketAfter int
	require.NoError(t, target.QueryRow(t.Context(), disabled).Scan(&after, &bucketAfter))
	require.Zero(t, after)
	require.Zero(t, bucketAfter)
}

// A credential a family writes while the holders trigger is disabled meets the admission
// predicate once after the load; an undeclared role fails the import with its count and nothing commits.
func TestImportRefusesUndeclaredCredentialRolesWithCount(t *testing.T) {
	source, target := testkit.EmptyDatabase(t), testkit.EmptyDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, migrations.Up(ctx, target))
	family := func(ctx context.Context, _, write pgx.Tx, _ Report) error {
		_, err := write.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES('00000000-0000-0000-0000-00000000000b',public.platform_id(),'associate')`)
		return err
	}
	report := Report{}
	err := executeImport(t.Context(), source, target, nil, report, classify.Result{},
		filepath.Join(t.TempDir(), "receipt.json"), time.Now(), []Family{family}, io.Discard, false)
	require.ErrorContains(t, err, "1 imported credentials carry a role no declaration admits")
	require.Equal(t, int64(1), report["credential_role_admission"].Skipped)
	var stored int
	require.NoError(t, target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE role::text='associate'`).Scan(&stored))
	require.Zero(t, stored)
}
