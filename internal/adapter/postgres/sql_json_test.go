package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The statements below used to build JSON in SQL (S27-NO-JSON-IN-DB). Each test keeps the replaced SQL as its oracle and
// requires the value Go builds to be the one that SQL produced.

func TestAboutCoordinatesMatchTheirSQLForm(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	located := `{"city":"Delft","country":"NL","lat":52.011577,"lng":4.357068}`
	actor, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	for _, point := range []app.Coordinates{{Latitude: 52.011577, Longitude: 4.357068}, {Latitude: 0.1 + 0.2, Longitude: -1e-7},
		{Latitude: -33.8688197, Longitude: 151.2092955}, {Latitude: 1e21, Longitude: 0}} {
		_, err := pool.Exec(ctx, `UPDATE profile SET location=$2::jsonb WHERE entity_id=$1`, actor, located)
		require.NoError(t, err)
		var want, got string
		require.NoError(t, pool.QueryRow(ctx, `SELECT ($1::jsonb||jsonb_build_object('lat',$2::float8,'lng',$3::float8))::text`,
			located, point.Latitude, point.Longitude).Scan(&want))
		require.NoError(t, store.StoreAboutCoordinates(ctx, actor, json.RawMessage(located), point))
		require.NoError(t, pool.QueryRow(ctx, `SELECT location::text FROM profile WHERE entity_id=$1`, actor).Scan(&got))
		require.Equal(t, want, got)
	}
	require.NoError(t, store.StoreAboutCoordinates(ctx, actor, json.RawMessage(`{"city":"Elsewhere"}`), app.Coordinates{Latitude: 1}))
	var kept string
	require.NoError(t, pool.QueryRow(ctx, `SELECT location->>'city' FROM profile WHERE entity_id=$1`, actor).Scan(&kept))
	require.NotEqual(t, "Elsewhere", kept, "an address changed since the geocoding read keeps its value")
}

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

// TestRewrittenStatementsPlanAsKeyedReads runs a changed statement that no other test of this package reaches, so the plan
// guard checks its executed and generic plans.
func TestRewrittenStatementsPlanAsKeyedReads(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	user, _ := modelUser(t, pool)
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	rollback := errors.New("rolled back")
	err = writeOnly(ctx, store, func(ctx context.Context, b *BoundStore) error {
		require.NoError(t, b.q.SeedInvitationLanguage(ctx, sqlc.SeedInvitationLanguageParams{Actor: user, Author: core,
			Value: []byte(`{"language":"nl","language_offer_answered":true}`)}))
		return rollback
	})
	require.ErrorIs(t, err, rollback)
}
