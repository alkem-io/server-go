package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Round-trips the generated entity queries against a live database.
// Requires migrations applied and a reachable database.
//
//nolint:gocyclo // linear scenario script
func TestSqlcEntityRoundTrip(t *testing.T) {
	ctx := context.Background()
	conn := testkit.RegistryDatabase(t)

	q := sqlc.New(conn)

	platform, err := q.GetEntityByID(ctx, uuid.MustParse("00000000-0000-0000-0000-000000000001"))
	if err != nil {
		t.Fatalf("platform entity not found (bootstrap not applied?): %v", err)
	}
	if platform.EntityType != "platform" || platform.ParentID != platform.ID { // its own parent
		t.Fatalf("unexpected platform row: %+v", platform)
	}

	handle := "sqlc-smoke-" + uuid.NewString()
	// Use 'licensing' ('audience' was dropped): specialization_table IS NULL so the deferred completeness
	// trigger is a no-op, and requires_profile=false so no profile row is needed.
	var shimID uuid.UUID
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,handle,created_by)
 VALUES('licensing',$1,$2,'00000000-0000-0000-0000-00000000000b') RETURNING id`, platform.ID, handle).Scan(&shimID))
	shim, err := q.GetEntityByID(ctx, shimID)
	require.NoError(t, err)
	require.Equal(t, &handle, shim.Handle)

	ancestors, err := q.GetEntityAncestors(ctx, shim.ID)
	if err != nil {
		t.Fatalf("GetEntityAncestors: %v", err)
	}
	if len(ancestors) != 1 || ancestors[0].ID != platform.ID || ancestors[0].Depth != 1 {
		t.Fatalf("expected single platform ancestor at depth 1, got %+v", ancestors)
	}

	found := false
	require.NoError(t, conn.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity WHERE parent_id=$1 AND id=$2)`, platform.ID, shim.ID).Scan(&found))
	if !found {
		t.Fatalf("created shim not among platform children")
	}
}
