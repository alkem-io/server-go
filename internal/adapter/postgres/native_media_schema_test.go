package postgres

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeMediaPayloadRequiresLocatorIdentityWithoutStoredInfo(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	registry, err := LoadRegistryDeclarations(t.Context(), pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	payload := map[string]any{
		"body": "image", "file_id": uuid.NewString(), "locator_id": uuid.NewString(), "media_type": "image",
		"refs": map[string]any{"actors": []string{}, "subjects": []string{}},
	}
	validate := func() error {
		raw, marshalErr := json.Marshal(payload)
		require.NoError(t, marshalErr)
		return registry.Schemas.Validate("native", "media", raw)
	}
	require.NoError(t, validate())
	locator := payload["locator_id"]
	delete(payload, "locator_id")
	require.Error(t, validate(), "a read cannot mint a missing locator")
	for _, invalid := range []any{nil, 42, "not-a-uuid"} {
		payload["locator_id"] = invalid
		require.Error(t, validate())
	}
	payload["locator_id"] = locator
	for _, field := range []string{"info", "url"} {
		payload[field] = "not persisted"
		require.Error(t, validate(), field)
		delete(payload, field)
	}
	require.NoError(t, validate())
}
