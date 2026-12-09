package kind

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSchemaInputReferenceKeepsStoredValidationIndependent(t *testing.T) {
	s, err := CompileSchemas(map[string][]byte{
		"stored/record": []byte(`{"type":"object","properties":{"text":{"type":"string"},"actor":{"type":"string"}},"required":["text","actor"],"additionalProperties":false}`),
		"input/record":  []byte(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
		"own/count":     []byte(`{"type":"integer"}`),
	})
	require.NoError(t, err)
	require.NoError(t, s.ResolveInputRefs(map[string]json.RawMessage{"stored/record": json.RawMessage(`{"namespace":"input","name":"record"}`)}))
	require.NoError(t, s.ValidateInput("stored", "record", []byte(`{"text":"hello"}`)))
	require.Error(t, s.Validate("stored", "record", []byte(`{"text":"hello"}`)))
	_, err = s.Normalize("stored", "record", []byte(`{"text":"hello"}`))
	require.Error(t, err)
	require.NoError(t, s.Validate("stored", "record", []byte(`{"text":"hello","actor":"alice"}`)))
	require.Error(t, s.ValidateInput("stored", "record", []byte(`{"text":"hello","actor":"alice"}`)))
	require.NoError(t, s.ValidateInput("own", "count", []byte(`1`)))
	require.Error(t, s.ValidateInput("own", "count", []byte(`"1"`)))
	require.Error(t, s.ValidateInput("missing", "row", []byte(`{}`)))
	require.Error(t, (*Schemas)(nil).ValidateInput("stored", "record", []byte(`{}`)))
}

func TestSchemaInputReferenceRefusesBrokenStartupDeclarations(t *testing.T) {
	s, err := CompileSchemas(map[string][]byte{"input/record": []byte(`{"type":"object"}`)})
	require.NoError(t, err)
	for _, raw := range []string{`null`, `[]`, `"input/record"`, `{`, `{}`, `{"namespace":"input","name":3}`, `{"namespace":"input","name":"record","extra":true}`, `{"namespace":"input","name":"record"} {}`, `{"namespace":"input","name":"missing"}`} {
		t.Run(raw, func(t *testing.T) {
			require.Error(t, s.ResolveInputRefs(map[string]json.RawMessage{"stored/record": json.RawMessage(raw)}))
		})
	}
	require.Error(t, (*Schemas)(nil).ResolveInputRefs(nil))
}
