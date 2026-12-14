package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The platform is its own parent, so every upward walk must stop where parent_id = id. The ancestor
// walk of the repository and of the schema function terminate at the platform, from the platform and from a deep
// entity.
func TestUpwardWalksStopAtThePlatform(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	platform := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	deep := uuid.MustParse("00000000-0000-0000-0000-000000000035") // a forum category: category -> forum -> platform
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := provisioningFixtureContext(t, store)

	ancestors, err := store.Entities().FindAncestors(ctx, platform)
	require.NoError(t, err)
	require.Empty(t, ancestors, "the platform has no ancestor other than itself")

	ancestors, err = store.Entities().FindAncestors(ctx, deep)
	require.NoError(t, err)
	require.Len(t, ancestors, 2)
	require.Equal(t, entity.Type("forum"), ancestors[0].Type)
	require.Equal(t, platform, ancestors[1].ID)
	require.Equal(t, platform, ancestors[1].ParentID, "the walk ends at the platform, its own parent")

	for _, start := range []uuid.UUID{platform, deep} {
		var depth int
		var last uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT max(depth),(array_agg(id ORDER BY depth DESC))[1] FROM entity_ancestors($1)`, start).Scan(&depth, &last))
		require.Equal(t, platform, last)
		require.Less(t, depth, 3)
	}
}
