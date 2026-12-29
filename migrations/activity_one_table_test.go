package migrations_test

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// Making activity one table (0053) keeps every row and its row_id, and new rows continue above every row_id the old
// identity issued: the id of a deleted row, the highest one included, is never issued again, as before the upgrade.
func TestUpgradeToOneActivityTableNeverReissuesADeletedRowID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	released := fstest.MapFS{}
	for _, name := range names {
		if name < "0053" {
			body, err := migrations.FS.ReadFile(name)
			require.NoError(t, err)
			released[name] = &fstest.MapFile{Data: body}
		}
	}
	require.Contains(t, released, "0052_space_last_activity_read_field.up.sql", "the released chain runs up to the version before the upgrade")
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	// rows over 30 months: the older ones stay in the default partition, the recent ones move to their monthly partitions
	_, err = pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload,visibility,created_at)
 SELECT 'post-created',platform_id(),platform_id(),platform_id(),platform_id(),jsonb_build_object('n',g),g%7<>0,
  date_trunc('month',now())-(g%30)*interval '1 month'+g*interval '1 minute'
 FROM generate_series(1,300) g`)
	require.NoError(t, err)
	var partitions int
	require.NoError(t, pool.QueryRow(ctx, `SELECT ensure_partitions('activity',1)`).Scan(&partitions))
	require.Positive(t, partitions)
	var deleted int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 VALUES('post-created',platform_id(),platform_id(),platform_id(),platform_id()) RETURNING row_id`).Scan(&deleted))
	_, err = pool.Exec(ctx, `DELETE FROM activity WHERE row_id=$1`, deleted)
	require.NoError(t, err)
	const digest = `SELECT count(*),max(row_id),md5(string_agg(concat_ws('|',row_id,id,type,actor_id,subject_id,scope_id,root_id,
 payload::text,visibility,created_at),',' ORDER BY row_id)) FROM activity`
	var before, after struct {
		rows, highest int64
		sum           string
	}
	require.NoError(t, pool.QueryRow(ctx, digest).Scan(&before.rows, &before.highest, &before.sum))
	require.Equal(t, int64(300), before.rows)
	require.Less(t, before.highest, deleted, "the deleted row held the highest row_id")

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	require.NoError(t, pool.QueryRow(ctx, digest).Scan(&after.rows, &after.highest, &after.sum))
	require.Equal(t, before, after, "every row keeps its row_id and its values")
	var kind string
	var children int
	require.NoError(t, pool.QueryRow(ctx, `SELECT c.relkind::text,(SELECT count(*) FROM pg_inherits WHERE inhparent=c.oid)
 FROM pg_class c WHERE c.oid='public.activity'::regclass`).Scan(&kind, &children))
	require.Equal(t, "r", kind, "activity is one plain table")
	require.Zero(t, children)
	var next int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 VALUES('post-created',platform_id(),platform_id(),platform_id(),platform_id()) RETURNING row_id`).Scan(&next))
	require.Equal(t, deleted+1, next, "a new row continues above the deleted row's id, never reissuing it")
}
