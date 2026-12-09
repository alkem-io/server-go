package kind

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegistrySchemasFailClosed(t *testing.T) {
	_, err := CompileSchemas(map[string][]byte{"ns/broken": []byte(`{"type":"object","required":"not-a-list"}`)})
	require.Error(t, err, "a value_schema that does not compile stops startup")

	s, err := CompileSchemas(map[string][]byte{"ns/closed": []byte(`{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":false}`)})
	require.NoError(t, err)
	require.NoError(t, s.Validate("ns", "closed", []byte(`{"a":"x"}`)))
	require.Error(t, s.Validate("ns", "closed", []byte(`{"b":1}`)))
	require.Error(t, s.Validate("ns", "other", []byte(`{}`)), "a row without a schema fails closed")
	require.Error(t, (*Schemas)(nil).Validate("ns", "closed", []byte(`{}`)), "no compiled registry fails closed")
}
