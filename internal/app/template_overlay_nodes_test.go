package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTemplateOverlayComparesChildrenByParentAndPosition(t *testing.T) {
	decode := func(raw string) map[string]json.RawMessage {
		t.Helper()
		var envelope map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(raw), &envelope))
		return envelope
	}
	source := decode(`{"root":"a","nodes":[{"key":"a","type":"post","profile":{"display_name":"Source"},"data":{"content_kind":"text","settings":{"retained":true}}},{"key":"b","parent":"a","type":"document","profile":{"display_name":"First"},"data":{"engine":"yjs","stage":"original"}},{"key":"d","parent":"b","type":"document","profile":{"display_name":"Nested"}},{"key":"c","parent":"a","type":"document","profile":{"display_name":"Second"}}]}`)
	for _, input := range []string{
		`{"root":"new","nodes":[{"key":"new","type":"post","parent":"destination","profile":{"display_name":"Override"},"data":{"content_kind":"text","settings":{}}}]}`,
		`{"root":"new","nodes":[{"key":"new","type":"post","profile":{}},{"key":"one","parent":"new","type":"document","profile":{"display_name":"First"},"data":{"engine":"yjs","stage":"original"}},{"key":"two","parent":"new","type":"document","profile":{"display_name":"Second"}},{"key":"nested","parent":"one","type":"document","profile":{"display_name":"Nested"}}]}`,
	} {
		parsed, err := validateTemplateOverlayNodes(source, decode(input))
		require.NoError(t, err)
		require.Equal(t, 0, parsed.index)
		require.Len(t, parsed.nodes, 4)
		require.JSONEq(t, `"post"`, string(parsed.source["type"]))
		require.JSONEq(t, `"post"`, string(parsed.supplied["type"]))
	}
	for _, trial := range []struct{ input, path string }{
		{`{"root":"x","nodes":[{"key":"x","type":"post"},{"key":"first","parent":"x","type":"document"}]}`, "/children"},
		{`{"root":"x","nodes":[{"key":"x","type":"post"},{"key":"first","parent":"x","type":"document","profile":{"display_name":"Second"}},{"key":"second","parent":"x","type":"document","profile":{"display_name":"First"}}]}`, "/children[0]/profile"},
		{`{"root":"x","nodes":[{"key":"x","type":"post"},{"key":"first","parent":"x","type":"document","data":{"stage":"changed"}},{"key":"second","parent":"x","type":"document"}]}`, "/children[0]/data/stage"},
		{`{"root":"x","nodes":[{"key":"x","type":"post","id":"not-portable"}]}`, "/id"},
		{`{"root":"x","nodes":[{"key":"x","type":"post"},{"key":"x","type":"document","parent":"x"}]}`, ".key"},
		{`{"root":"x","nodes":[{"key":"x","type":"post"},{"key":"child","parent":"absent","type":"document"}]}`, ".parent"},
		{`{"root":"absent","nodes":[{"key":"x","type":"post"}]}`, ".parent"},
	} {
		t.Run(trial.path, func(t *testing.T) {
			parsed, err := validateTemplateOverlayNodes(source, decode(trial.input))
			require.Nil(t, parsed)
			require.ErrorIs(t, err, ErrValidation)
			require.Contains(t, err.Error(), trial.path)
		})
	}
}
