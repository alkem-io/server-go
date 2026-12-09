package graphql_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func TestJSONScalarPreservesEmptyCollectionsAndNull(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"array", []any{}}, {"object", map[string]any{}}, {"null", nil},
		{"nested", map[string]any{"items": []any{}, "object": map[string]any{}, "absent": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := model.UnmarshalJSON(tc.value)
			require.NoError(t, err)
			var encoded bytes.Buffer
			model.MarshalJSON(value).MarshalGQL(&encoded)
			var decoded any
			require.NoError(t, json.Unmarshal(encoded.Bytes(), &decoded))
			require.Equal(t, tc.value, decoded)
		})
	}
}
