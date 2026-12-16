package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestRegistryInputSchemaReferencesResolveAtStartup(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{`{"namespace":"core","name":"form_answers"}`, `null`, `{"namespace":"missing","name":"row"}`, `{"namespace":"core"}`} {
		t.Run(ref, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			source := pgscope.New(pool)
			ctx := provisioningFixtureContext(t, NewStore(source, deploymentconfig.DefaultCorePolicy()))
			require.NoError(t, source.WithSession(ctx, 0, func(ctx context.Context, session *pgscope.Session) error {
				require.NoError(t, session.Write(ctx, 0, func(ctx context.Context, view *pgscope.View) error {
					_, err := view.Exec(ctx, `UPDATE attribute_type SET options=options||jsonb_build_object('input_schema_ref',$1::jsonb) WHERE namespace='core' AND name='purpose'`, ref)
					return err
				}))
				loaded, err := LoadRegistry(ctx, session, kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(source, deploymentconfig.DefaultCorePolicy())))
				if ref == `{"namespace":"core","name":"form_answers"}` {
					require.NoError(t, err)
					require.NoError(t, loaded.Schemas.ValidateInput("core", "purpose", []byte(`[]`)))
					require.Error(t, loaded.Schemas.Validate("core", "purpose", []byte(`[]`)))
				} else {
					require.ErrorContains(t, err, "input_schema_ref")
				}
				return nil
			}))
		})
	}
}

func TestRegistryInputSchemaTargetMustCompile(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `UPDATE attribute_type SET value_schema='{"type":"object","required":"invalid"}'::jsonb WHERE namespace='core' AND name='form_answers'`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=options||'{"input_schema_ref":{"namespace":"core","name":"form_answers"}}'::jsonb WHERE namespace='core' AND name='purpose'`)
	require.NoError(t, err)
	_, err = LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.ErrorContains(t, err, "value_schema")
}
