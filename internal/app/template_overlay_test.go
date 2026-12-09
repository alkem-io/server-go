package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestTemplateRootProfileOverlayPreservesOmittedFields(t *testing.T) {
	profile, err := overlayTemplateRootProfile(
		json.RawMessage(`{"display_name":"Template","description":"Retained","location":{"city":"Source","country":"NL"}}`),
		json.RawMessage(`{"display_name":"New root","tagline":null,"location":{"city":"Destination"}}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"display_name":"New root","description":"Retained","tagline":null,"location":{"city":"Destination"}}`, string(profile))
}

func TestTemplateRootProfileOverlayRequiresTwoObjects(t *testing.T) {
	for _, invalid := range []string{`null`, `[]`, `"profile"`, `{`} {
		t.Run(invalid, func(t *testing.T) {
			for _, pair := range [][2]json.RawMessage{
				{json.RawMessage(invalid), json.RawMessage(`{}`)},
				{json.RawMessage(`{}`), json.RawMessage(invalid)},
			} {
				profile, err := overlayTemplateRootProfile(pair[0], pair[1])
				require.ErrorIs(t, err, domain.ErrInvalid)
				require.Nil(t, profile)
			}
		})
	}
}
