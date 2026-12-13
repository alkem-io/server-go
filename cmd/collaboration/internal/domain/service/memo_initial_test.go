package service

import (
	"strings"
	"testing"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/stretchr/testify/require"
)

func TestEncodeMemoMarkdown(t *testing.T) {
	input := "# Heading\n\n<strong>Bold</strong> _italic_ ~~strike~~ and `tick`.\n\n" +
		"> Quoted\n\n- first\n  - nested\n\n3. third\n\n```go\nprintln(1)\n```\n\n" +
		"[Docs](https://example.test/docs) ![_alt_](https://example.test/image.png)\n\n" +
		"| A | B |\n| --- | --- |\n| <br> | value |"
	update, err := EncodeMemoMarkdown(t.Context(), input, defaultMaxDocBytes)
	require.NoError(t, err)
	doc := ycrdt.NewDoc("")
	defer doc.Destroy()
	require.NoError(t, ycrdt.ApplyUpdateV2(doc, update, nil))
	paragraph, ok := doc.GetXMLFragment(memoRoot).Get(1).(*ycrdt.YXmlElement)
	require.True(t, ok)
	require.EqualValues(t, 1, paragraph.GetLength())
	require.IsType(t, &ycrdt.YXmlText{}, paragraph.Get(0))
	md, err := renderSavedMemo(t.Context(), doc, defaultMaxDocBytes)
	require.NoError(t, err)
	for _, present := range []string{"# Heading", "**Bold**", "_italic_", "~~strike~~", "`tick`", "> Quoted",
		"first", "nested", "third", "println(1)", "[Docs](https://example.test/docs)",
		"![alt](https://example.test/image.png)", "| A | B |", "value"} {
		require.Contains(t, md, present)
	}
	require.Contains(t, md, "**Bold** _italic_ ~~strike~~ and `tick`.")
	require.NotContains(t, md, "<br>")

	update, err = EncodeMemoMarkdown(t.Context(), "Before<br>After", defaultMaxDocBytes)
	require.NoError(t, err)
	parts := ycrdt.NewDoc("")
	defer parts.Destroy()
	require.NoError(t, ycrdt.ApplyUpdateV2(parts, update, nil))
	require.EqualValues(t, 3, parts.GetXMLFragment(memoRoot).GetLength())
	md, err = renderSavedMemo(t.Context(), parts, defaultMaxDocBytes)
	require.NoError(t, err)
	require.Contains(t, md, "Before")
	require.Contains(t, md, "After")
	_, err = EncodeMemoMarkdown(t.Context(), strings.Repeat("x", defaultMaxDocBytes+1), defaultMaxDocBytes)
	require.ErrorIs(t, err, ErrInitialMarkdown)
}
