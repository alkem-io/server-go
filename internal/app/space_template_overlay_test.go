package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestSpaceTemplateOverlayPreservesSourceAndOverridesRootProfile(t *testing.T) {
	body := json.RawMessage(`{"root":"source","nodes":[{"key":"source","type":"space","profile":{"display_name":"Source","description":"Retained"},"data":{"kind":"space","settings":{"source":true}}},{"key":"child","parent":"source","type":"space","profile":{"display_name":"Child"},"data":{"kind":"space"}}],"references":[{"owner":"source","role":"related","target":{"local":"child"}}]}`)
	input := json.RawMessage(`{"root":"input","nodes":[{"key":"input","type":"space","profile":{"display_name":"Destination"},"data":{"kind":"space"}}],"references":[]}`)
	before := string(body)
	result, err := overlaySpaceTemplate(body, input)
	require.NoError(t, err)
	var original, merged map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &original))
	require.NoError(t, json.Unmarshal(result, &merged))
	require.JSONEq(t, string(original["root"]), string(merged["root"]))
	require.JSONEq(t, string(original["references"]), string(merged["references"]))
	var nodes, source []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(merged["nodes"], &nodes))
	require.NoError(t, json.Unmarshal(original["nodes"], &source))
	require.Len(t, nodes, 2)
	require.Equal(t, source[1], nodes[1])
	require.JSONEq(t, string(source[0]["data"]), string(nodes[0]["data"]))
	require.JSONEq(t, `{"display_name":"Destination","description":"Retained"}`, string(nodes[0]["profile"]))
	require.Equal(t, before, string(body))
}

func TestSpaceTemplateOverlayKeepsItsSpaceOnlyCut(t *testing.T) {
	post := json.RawMessage(`{"root":"post","nodes":[{"key":"post","type":"post","profile":{},"data":{"content_kind":"text"}}]}`)
	_, err := overlaySpaceTemplate(post, post)
	require.ErrorIs(t, err, domain.ErrInvalid, "matching post definitions do not widen the space intent")
}

func TestSpaceTemplateOverlayRejectsMalformedSourceOrDescription(t *testing.T) {
	space := json.RawMessage(`{"root":"space","nodes":[{"key":"space","type":"space","profile":{},"data":{"kind":"space"}}]}`)
	_, err := overlaySpaceTemplate(json.RawMessage(`{`), space)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = overlaySpaceTemplate(space, json.RawMessage(`{`))
	require.ErrorIs(t, err, domain.ErrInvalid)
}
