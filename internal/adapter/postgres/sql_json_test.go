package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The file-repair page used to build each row's carrier columns into a JSON object in SQL (S27-NO-JSON-IN-DB); the test
// keeps that read as its oracle and requires the map Go builds from the columns to be the one it produced.

func TestFileRepairPagesMatchTheBuiltObjectRead(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	actor, _ := modelUser(t, pool)
	_, _ = modelUser(t, pool)
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	_, err = pool.Exec(ctx, `UPDATE profile SET description=NULL,tagline='a "quoted" \\ tagline' WHERE entity_id=$1`, actor)
	require.NoError(t, err)
	read := 0
	for _, carrier := range fileref.StorageCarriers() {
		plan := repairPlan(carrier)
		rows, err := readValue(ctx, store, func(ctx context.Context, bound *BoundStore) ([]fileRepairRow, error) {
			return plan.page(ctx, bound, fileRepairCursor{})
		})
		require.NoError(t, err, carrier.Table)
		// The replaced read built each row's carrier columns into one object.
		objects := make([]string, 0, len(carrier.Columns))
		for _, name := range carrier.Columns {
			objects = append(objects, fmt.Sprintf("'%s',c.%s::text", name, name))
		}
		order := plan.keyColumn
		if carrier.Table == "entity_attribute" {
			order += "," + plan.secondaryColumn
		}
		built, err := pool.Query(ctx, "SELECT jsonb_build_object("+strings.Join(objects, ",")+") FROM "+carrier.Table+" c"+plan.joinSQL+
			" ORDER BY "+order+" LIMIT 100")
		require.NoError(t, err, carrier.Table)
		want := []map[string]*string{}
		for built.Next() {
			var values map[string]*string
			require.NoError(t, built.Scan(&values))
			want = append(want, values)
		}
		require.NoError(t, built.Err())
		got := make([]map[string]*string, len(rows))
		for i, row := range rows {
			got[i] = row.values
		}
		require.Equal(t, want, got, carrier.Table)
		read += len(rows)
	}
	require.NotZero(t, read, "the fixture holds carrier rows")
}
