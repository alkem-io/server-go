package kind

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegistrySchemasAssertDeclaredFormats(t *testing.T) {
	schemas, err := CompileSchemas(map[string][]byte{
		"facts/resource":    []byte(`{"type":"object","properties":{"resource_id":{"type":"string","format":"uuid"}},"required":["resource_id"],"additionalProperties":false}`),
		"settings/deadline": []byte(`{"type":"string","format":"date-time"}`),
		"settings/typing":   []byte(`{"type":"string","format":"duration"}`),
	})
	require.NoError(t, err)
	for _, tc := range []struct{ name, namespace, row, valid, invalid string }{
		{"uuid", "facts", "resource", `{"resource_id":"018f1300-0000-7000-8000-000000000001"}`, `{"resource_id":"not-a-uuid"}`},
		{"date-time", "settings", "deadline", `"2026-10-22T12:34:56Z"`, `"2026-02-30T12:34:56Z"`},
		{"duration", "settings", "typing", `"PT30S"`, `"30 seconds"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, schemas.Validate(tc.namespace, tc.row, []byte(tc.valid)))
			require.Error(t, schemas.Validate(tc.namespace, tc.row, []byte(tc.invalid)))
		})
	}
}
