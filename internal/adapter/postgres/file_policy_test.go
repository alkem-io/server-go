package postgres_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestF2C5RegistryRefusesInvalidDeclaredFilePolicy(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	var original []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT options FROM entity_type_config WHERE entity_type='platform'`).Scan(&original))
	for _, tc := range []struct{ name, path, value, refusal string }{
		{"processing scalar", "{file_processing}", `"invalid"`, "file processing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set($1::jsonb,$2::text[],$3::jsonb) WHERE entity_type='platform'`, original, tc.path, tc.value)
			require.NoError(t, err)
			_, err = postgres.LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
			require.ErrorContains(t, err, tc.refusal)
			_, err = pool.Exec(ctx, `UPDATE entity_type_config SET options=$1 WHERE entity_type='platform'`, original)
			require.NoError(t, err)
			_, err = postgres.LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
			require.NoError(t, err, "repairing the exact declaration must permit startup again")
		})
	}
}
