package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// #395: credential types projected before the upgrade lack the second factors; the upgrade has the next start
// re-project every identity by removing the capture bootstrap mark.
func TestUpgradeReprojectsIdentitiesForTheirSecondFactors(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	released := fstest.MapFS{}
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	for _, name := range names {
		if strings.HasSuffix(name, "_identity_capture_second_factors.up.sql") {
			break
		}
		body, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		released[name] = &fstest.MapFile{Data: body}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	_, err = pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT platform_id(),id,to_jsonb(now()::text),'00000000-0000-0000-0000-00000000000b' FROM attribute_type
 WHERE namespace='identity.capture' AND name='bootstrapped_at'`)
	require.NoError(t, err)
	bootstrapped := func() (marked bool) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT authz_identity_bootstrap_read() IS NOT NULL`).Scan(&marked))
		return marked
	}
	require.True(t, bootstrapped())

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	require.False(t, bootstrapped(), "the next start walks every identity again")
}
