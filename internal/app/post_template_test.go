package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPostTemplateOverlayRetainsDefinitionsAndIndependentChildren(t *testing.T) {
	body := json.RawMessage(`{"v":1,"root":"source","nodes":[{"key":"source","type":"post","profile":{"display_name":"Source","description":"Retained","tagline":"Old"},"attributes":[{"type":"core.demo","value":true}],"data":{"content_kind":"text","settings":{"source":true},"response_policy":{"accept_new":false}}},{"key":"document","parent":"source","type":"document","data":{"has_content":false}}],"references":[{"owner":"source","role":"related","target":{"local":"document"}}],"bindings":{"assets":{},"documents":{}},"files":[],"assets":{},"artifacts":{}}`)
	input := json.RawMessage(`{"v":1,"root":"new","nodes":[{"key":"new","type":"post","profile":{"display_name":"Destination","tagline":null},"attributes":[],"data":{"content_kind":"text","settings":{},"response_policy":{}}}],"references":[],"bindings":{"assets":{},"documents":{}},"files":[],"assets":{},"artifacts":{}}`)
	before := string(body)
	result, err := overlayPostTemplate(body, input)
	require.NoError(t, err)
	envelope, nodes, index, err := postBlueprintRoot(result)
	require.NoError(t, err)
	require.JSONEq(t, `"source"`, string(envelope["root"]))
	require.Len(t, nodes, 2)
	require.JSONEq(t, `{"display_name":"Destination","description":"Retained","tagline":null}`, string(nodes[index]["profile"]))
	require.JSONEq(t, `{"content_kind":"text","settings":{"source":true},"response_policy":{"accept_new":false}}`, string(nodes[index]["data"]))
	require.Equal(t, before, string(body), "overlay does not rewrite the template transport")

	var supplied map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(input, &supplied))
	supplied["nodes"], err = json.Marshal([]map[string]json.RawMessage{nodes[index]})
	require.NoError(t, err)
	supplied["references"] = envelope["references"]
	supplied["root"] = envelope["root"]
	equal, err := json.Marshal(supplied)
	require.NoError(t, err)
	_, err = overlayPostTemplate(body, equal)
	require.NoError(t, err, "equal nonempty definitions are retained once from the source")
}

func TestPostTemplateOverlayRefusesConflictingFieldsAndExtraRoots(t *testing.T) {
	body := json.RawMessage(`{"v":1,"root":"p","nodes":[{"key":"p","type":"post","profile":{"display_name":"Source"},"attributes":[],"data":{"content_kind":"text","settings":{},"response_policy":{"accept_new":false}}}],"references":[],"bindings":{"assets":{},"documents":{}},"assets":{},"artifacts":{}}`)
	for _, trial := range []struct{ input, path string }{
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"data":{"content_kind":"poll"}}]}`, "blueprint.nodes/data/content_kind"},
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"data":{"content_kind":"text","response_policy":{"accept_new":true}}}]}`, "blueprint.nodes/data/response_policy"},
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"attributes":[{"type":"core.new","value":true}],"data":{"content_kind":"text"}}]}`, "blueprint.nodes/attributes"},
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"data":{"content_kind":"text"}}],"assets":{"pending":{}}}`, "blueprint.assets"},
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"data":{"content_kind":"text"}}],"artifacts":{"p":{"pending":true}}}`, "blueprint.artifacts"},
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"data":{"content_kind":"text"}}],"bindings":{"assets":{"pending":"locator"}}}`, "blueprint.bindings/assets"},
		{`{"root":"p","nodes":[{"key":"p","type":"post","profile":{},"data":{"content_kind":"text"}},{"key":"child","parent":"p","type":"post"}]}`, "blueprint.nodes/children"},
	} {
		t.Run(trial.path, func(t *testing.T) {
			result, err := overlayPostTemplate(body, json.RawMessage(trial.input))
			require.ErrorIs(t, err, ErrValidation)
			require.Contains(t, err.Error(), trial.path)
			require.Nil(t, result)
		})
	}
}
