package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestOverlayPostTemplateRejectsMalformedTransport(t *testing.T) {
	overlay := json.RawMessage(`{"root":"post","nodes":[{"key":"post","type":"post","profile":{}}]}`)

	for _, tc := range []struct {
		name string
		body json.RawMessage
	}{
		{name: "broken body", body: json.RawMessage(`{"nodes":`)},
		{name: "post data has an invalid content kind", body: json.RawMessage(`{"v":1,"root":"post","nodes":[{"key":"post","type":"post","profile":{"display_name":"Post"},"data":{"content_kind":1,"settings":{},"response_policy":{}}}],"references":[],"bindings":{"assets":{},"documents":{}},"files":[],"assets":{},"artifacts":{}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := overlayPostTemplate(tc.body, overlay)
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.Nil(t, result)
		})
	}
}

func TestTemplateAndSpaceBlueprintsRejectMalformedNodeTrees(t *testing.T) {
	overlay := json.RawMessage(`{"root":"post","nodes":[{"key":"post","type":"post","profile":{}}]}`)
	result, err := overlayPostTemplate(json.RawMessage(`{"root":"post","nodes":{}}`), overlay)
	require.ErrorIs(t, err, ErrValidation)
	require.Nil(t, result)
}
