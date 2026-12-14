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

func TestChoiceSetSettingsCarriersCompileAndRejectUndeclaredFields(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	registry, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	rows, err := pool.Query(ctx, `SELECT namespace,name FROM attribute_type WHERE kind='choice_set' ORDER BY namespace,name`)
	require.NoError(t, err)
	defer rows.Close()
	count := 0
	for rows.Next() {
		var namespace, name string
		require.NoError(t, rows.Scan(&namespace, &name))
		require.NoError(t, registry.Schemas.Validate("attribute_type_settings", namespace+"/"+name, []byte(`{}`)), name)
		require.Error(t, registry.Schemas.Validate("attribute_type_settings", namespace+"/"+name, []byte(`{"undeclared":true}`)), name)
		valid := []byte(`{}`)
		if namespace == "core" && name == "assistant_capabilities" {
			valid = []byte(`{"display_name":"Fixture capability","kind":"READ"}`)
		}
		require.NoError(t, registry.Schemas.Validate(namespace, name, valid), name)
		require.Error(t, registry.Schemas.Validate(namespace, name, []byte(`{"undeclared":true}`)), name)
		count++
	}
	require.NoError(t, rows.Err())
	require.Positive(t, count)
	stageDefaults, err := registry.Schemas.Normalize("attribute_type_settings", "core/stage", []byte(`{}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"min":1}`, string(stageDefaults))
	for _, tc := range []struct{ owner, normalized string }{
		{"space", `{"min":1,"max":8,"protected_first":0}`},
		{"post", `{"min":1,"max":20,"protected_first":1}`},
	} {
		var settings []byte
		require.NoError(t, pool.QueryRow(ctx, `SELECT options->'stage_settings' FROM entity_type_config WHERE entity_type::text=$1`, tc.owner).Scan(&settings))
		normalized, err := registry.Schemas.Normalize("attribute_type_settings", "core/stage", settings)
		require.NoError(t, err)
		require.JSONEq(t, tc.normalized, string(normalized), tc.owner)
	}
	stageSettings, err := registry.Schemas.Normalize("attribute_type_settings", "core/stage", []byte(`{"min":1,"max":null,"protected_first":2}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"min":1,"max":null,"protected_first":2}`, string(stageSettings))
	require.Error(t, registry.Schemas.Validate("attribute_type_settings", "core/stage", []byte(`{"protected_first":-1}`)))
	require.Error(t, registry.Schemas.Validate("attribute_type_settings", "core/stage", []byte(`{"colour":"red"}`)))
}
