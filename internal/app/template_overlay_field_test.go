package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTemplateOverlayFieldsOmitScaffoldingAndRefuseChangedDefinitions(t *testing.T) {
	source := json.RawMessage(`{"response_kind":"form","settings":{"title":"Source","count":9007199254740993}}`)
	for _, supplied := range []string{"", `{}`, `[]`, `{"settings":{"count":9007199254740993,"title":"Source"},"response_kind":"form"}`} {
		require.NoError(t, validateTemplateOverlayField("blueprint.nodes.data", source, json.RawMessage(supplied)))
	}
	for _, supplied := range []string{`null`, `false`, `{`, `{} {}`, `{"settings":{"count":9007199254740992,"title":"Source"},"response_kind":"form"}`} {
		err := validateTemplateOverlayField("blueprint.nodes.data", source, json.RawMessage(supplied))
		require.ErrorIs(t, err, ErrValidation)
		require.Contains(t, err.Error(), "blueprint.nodes.data")
	}
	require.NoError(t, validateTemplateOverlayField("nullable", json.RawMessage(`null`), json.RawMessage(`null`)))
	require.ErrorIs(t, validateTemplateOverlayField("unknown", nil, json.RawMessage(`"new"`)), ErrValidation)
	require.ErrorIs(t, validateTemplateOverlayField("malformed source", json.RawMessage(`{`), json.RawMessage(`true`)), ErrValidation)
}
