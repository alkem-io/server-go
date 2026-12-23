package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestRegistryLoaderOutboxBindings(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	data, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err, "production outbox declarations must load")
	var activityBindings int
	for _, binding := range data.Bindings {
		if binding.Capability == "activity" {
			activityBindings++
		}
		assert.NotContains(t, []string{"collab.seed.v1", "collab.reset.v1", "file.copy.v1"}, binding.Kind)
	}
	require.Equal(t, 13, activityBindings)
}

// TestParseOutboxBindings is a unit test for the outbox binding parser with a
// synthetic test-only binding that has a non-empty bindings map. This validates
// owner-based validation and conversion from a capability to a kind.Binding.
func TestParseOutboxBindings(t *testing.T) {
	t.Parallel()
	rows := []sqlc.LoadRegistryOutboxKindsRow{
		{
			Kind: "collab.seed.v1",
			Options: []byte(`{
				"destination": "collab_documents",
				"retention": {"published_max_age_seconds": 604800},
				"owner": "collab",
				"bindings": {
					"collab-svc": {
						"owner": "collab",
						"handler": "collab_init",
						"class":   "command",
						"replay":  true,
						"retention": "7d"
					}
				}
			}`),
		},
		{
			Kind: "file.copy.v1",
			Options: []byte(`{
				"destination": "file_documents",
				"retention": {"published_max_age_seconds": 604800},
				"owner": "file",
				"bindings": {
					"file-svc": {
						"owner": "file",
						"handler": "file_copy",
						"class":   "command",
						"replay":  false,
						"retention": "1d"
					}
				}
			}`),
		},
	}

	registry, err := parseOutboxRegistry(rows, nil)
	require.NoError(t, err)
	require.Len(t, registry.Bindings, 2)

	byKind := make(map[string]kind.Binding)
	for _, b := range registry.Bindings {
		byKind[b.Kind] = b
	}

	collab := byKind["collab.seed.v1"]
	assert.Equal(t, "collab-svc", collab.Capability)
	assert.True(t, collab.Replayable)

	file := byKind["file.copy.v1"]
	assert.Equal(t, "file-svc", file.Capability)
	assert.False(t, file.Replayable)
}

func TestParseOutboxBindingsReportsDecodeFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		options []byte
	}{
		{"invalid json", []byte(`not-json`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := []sqlc.LoadRegistryOutboxKindsRow{{Kind: "collab.seed.v1", Options: tc.options}}
			_, err := parseOutboxRegistry(rows, nil)
			assert.Error(t, err, "bad options must return error")
		})
	}
}
