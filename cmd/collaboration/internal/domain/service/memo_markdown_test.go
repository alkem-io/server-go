package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
)

func TestMemoMarkdownMatchesPinnedServer(t *testing.T) {
	body, err := os.ReadFile("testdata/memo-markdown/oracle.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples []struct {
		Name     string
		Snapshot []byte
		Markdown string
	}
	if err := json.Unmarshal(body, &samples); err != nil || len(samples) < 5 {
		t.Fatalf("memo oracle: got %d samples, err=%v", len(samples), err)
	}
	for _, sample := range samples {
		t.Run(sample.Name, func(t *testing.T) {
			doc := ycrdt.NewDoc("memo-oracle")
			defer doc.Destroy()
			if err := ycrdt.ApplyUpdateV2(doc, sample.Snapshot, nil); err != nil {
				t.Fatal(err)
			}
			got, err := renderSavedMemo(t.Context(), doc)
			if err != nil || got != sample.Markdown {
				t.Fatalf("memo differs from pinned serializer, err=%v\n got: %q\nwant: %q", err, got, sample.Markdown)
			}
			checkMemoTraversalBudgets(t, doc, sample.Markdown)
		})
	}
}

// A tighter traversal limit can refuse the document, but must never silently
// omit its deepest or last node.
func checkMemoTraversalBudgets(t *testing.T, doc *ycrdt.Doc, expected string) {
	t.Helper()
	for limit := range 40 {
		body, err := serializeMemoMarkdown(t.Context(), doc, limit)
		if err == nil && body == expected || errors.Is(err, ErrSavedContent) && body == "" {
			continue
		}
		t.Fatalf("depth limit %d changed the memo: %q, %v", limit, body, err)
	}
}

// TestMemoMarkdownNestingDepthLimit: a memo nested 32 deep renders whole; one nested 33 deep is refused with an error
// that names the depth found and the limit, in the saved-content class both routes map, and the initial Markdown route
// refuses the same nesting with the same named cause.
func TestMemoMarkdownNestingDepthLimit(t *testing.T) {
	nested := func(depth int) *ycrdt.Doc {
		doc := ycrdt.NewDoc("memo-nesting")
		var parent interface{ Push(ycrdt.ArrayAny) } = doc.GetXMLFragment(memoRoot)
		// Each quote is one level; the paragraph and its text take the last two.
		for range depth - 2 {
			quote := ycrdt.NewYXmlElement("blockquote")
			parent.Push(ycrdt.ArrayAny{quote})
			parent = quote
		}
		p, text := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
		parent.Push(ycrdt.ArrayAny{p})
		p.Push(ycrdt.ArrayAny{text})
		text.Insert(0, "deepest", ycrdt.Object{})
		return doc
	}
	deep := nested(memoNestingDepth)
	defer deep.Destroy()
	if got, err := renderSavedMemo(t.Context(), deep); err != nil || !strings.Contains(got, "deepest") {
		t.Fatalf("a memo nested %d deep: %q, %v", memoNestingDepth, got, err)
	}
	deeper := nested(memoNestingDepth + 1)
	defer deeper.Destroy()
	got, err := renderSavedMemo(t.Context(), deeper)
	if want := "memo nesting depth 33 exceeds the limit of 32: saved content cannot be read"; got != "" || !errors.Is(err, ErrSavedContent) || err.Error() != want {
		t.Fatalf("a memo nested 33 deep: %q, %v; want no bytes and %q", got, err, want)
	}
	_, err = EncodeMemoMarkdown(t.Context(), strings.Repeat("> ", 40)+"deepest", 0)
	if !errors.Is(err, ErrInitialMarkdown) || !strings.Contains(err.Error(), "memo nesting depth 33 exceeds the limit of 32") {
		t.Fatalf("initial Markdown nested 40 deep: %v", err)
	}
}

// TestMemoMarkdownHasNoOutputSizeLimit: a memo whose Markdown is larger than the 2 MiB once refused renders whole.
func TestMemoMarkdownHasNoOutputSizeLimit(t *testing.T) {
	doc := ycrdt.NewDoc("memo-large-output")
	defer doc.Destroy()
	p, text := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
	doc.GetXMLFragment(memoRoot).Push(ycrdt.ArrayAny{p})
	p.Push(ycrdt.ArrayAny{text})
	body := strings.Repeat("x", 3<<20)
	text.Insert(0, body, ycrdt.Object{})
	got, err := renderSavedMemo(t.Context(), doc)
	if err != nil || got != body {
		t.Fatalf("a %d-byte memo rendered %d bytes, %v", len(body), len(got), err)
	}
}

// TestMemoMarkdownHasNoNodeCount: a memo is not refused for how many nodes it
// has. Twenty thousand paragraphs, above the 16,384 nodes once refused, render,
// and the same count of Markdown paragraphs seeds a memo.
func TestMemoMarkdownHasNoNodeCount(t *testing.T) {
	const paragraphs = 20_000
	doc := ycrdt.NewDoc("memo-many-nodes")
	defer doc.Destroy()
	root := doc.GetXMLFragment(memoRoot)
	for range paragraphs {
		p, run := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
		root.Push(ycrdt.ArrayAny{p})
		p.Push(ycrdt.ArrayAny{run})
		run.Insert(0, "p", ycrdt.Object{})
	}
	got, err := renderSavedMemo(t.Context(), doc)
	if err != nil {
		t.Fatalf("a %d-paragraph memo was refused: %v", paragraphs, err)
	}
	if n := strings.Count(got, "p"); n != paragraphs {
		t.Fatalf("rendered %d paragraphs, want %d", n, paragraphs)
	}

	if _, err := EncodeMemoMarkdown(t.Context(), strings.TrimSuffix(strings.Repeat("p\n\n", paragraphs), "\n\n"), 0); err != nil {
		t.Fatalf("a %d-paragraph Markdown seed was refused: %v", paragraphs, err)
	}
}

func TestMemoMarkdownUnsupportedNestedContentNeverReturnsPartialMarkdown(t *testing.T) {
	for _, tc := range []struct {
		path string
		leaf string
		attr string
	}{
		{"", "$text", ""},
		{"codeBlock", "hardBreak", ""},
		{"paragraph", "image/paragraph", ""},
		{"blockquote/bulletList", "paragraph", ""},
		{"blockquote/bulletList/listItem/paragraph", "missing-inline-node", ""},
		{"blockquote/orderedList/listItem/codeBlock", "image", ""},
		{"orderedList/listItem", "$text", ""},
		{"bulletList/listItem", "unsupported", ""},
		{"bulletList/listItem", "orderedList", ""},
		{"", "table", ""},
		{"table", "tableRow", ""},
		{"table/tableRow", "paragraph", ""},
		{"table/tableRow/tableCell", "$text", ""},
		{"table/tableRow/tableCell", "unsupported", ""},
		{"table/tableRow/tableCell/paragraph", "unsupported", ""},
		{"blockquote/table/tableRow/tableCell", "unsupported", ""},
		{"", "horizontalRule/paragraph", ""},
		{"", "iframe/paragraph", ""},
		{"", "iframe", "scale"},
		{"paragraph", "$link", ""},
		{"paragraph", "$duplicate-mark", ""},
	} {
		t.Run(tc.path+"/"+tc.leaf, func(t *testing.T) {
			doc := ycrdt.NewDoc("bad-nested-memo")
			defer doc.Destroy()
			root := doc.GetXMLFragment(memoRoot)
			p := ycrdt.NewYXmlElement("paragraph")
			root.Push(ycrdt.ArrayAny{p})
			content := ycrdt.NewYXmlText()
			p.Push(ycrdt.ArrayAny{content})
			content.Insert(0, "must not leak", ycrdt.Object{})
			addBadMemoPath(root, strings.TrimPrefix(tc.path+"/"+tc.leaf, "/"), tc.attr)
			md, err := renderSavedMemo(t.Context(), doc)
			if !errors.Is(err, ErrSavedContent) || md != "" {
				t.Fatalf("invalid nested memo should fail closed; got %q, %v", md, err)
			}
		})
	}
}

func addBadMemoPath(root interface{ Push(content ycrdt.ArrayAny) }, path, attr string) {
	for name := range strings.SplitSeq(path, "/") {
		if strings.HasPrefix(name, "$") {
			text := ycrdt.NewYXmlText()
			root.Push(ycrdt.ArrayAny{text})
			marks := ycrdt.Object{}
			switch name {
			case "$link":
				marks = ycrdt.MakeObject("link", 42)
			case "$duplicate-mark":
				marks = ycrdt.MakeObject("bold", ycrdt.Object{}, "bold--AAAAAAAA", ycrdt.Object{})
			}
			text.Insert(0, "invalid", marks)
			return
		}
		node := ycrdt.NewYXmlElement(name)
		root.Push(ycrdt.ArrayAny{node})
		if attr != "" {
			node.SetAttribute("src", ycrdt.MakeObject(attr, 12))
		}
		root = node
	}
}

func TestMemoMarkdownRejectsMalformedAndUnboundedTraversal(t *testing.T) {
	for _, tt := range []struct {
		name   string
		setup  func(*ycrdt.YXmlFragment)
		depth  int
		cancel bool
		want   error
	}{
		{"unknown block", func(root *ycrdt.YXmlFragment) {
			root.Insert(0, ycrdt.ArrayAny{ycrdt.NewYXmlElement("unsupported")})
		}, 10, false, ErrSavedContent},
		{"unknown inline node after good text", func(root *ycrdt.YXmlFragment) {
			p := ycrdt.NewYXmlElement("paragraph")
			root.Push(ycrdt.ArrayAny{p})
			x := ycrdt.NewYXmlText()
			p.Insert(0, ycrdt.ArrayAny{x, ycrdt.NewYXmlElement("unsupported")})
			x.Insert(0, "must never escape in a partial response", ycrdt.Object{})
		}, 10, false, ErrSavedContent},
		{"non-heading level", func(root *ycrdt.YXmlFragment) {
			h := ycrdt.NewYXmlElement("heading")
			root.Push(ycrdt.ArrayAny{h})
			h.SetAttribute("level", 7)
		}, 10, false, ErrSavedContent},
		{"unsupported mark", func(root *ycrdt.YXmlFragment) {
			p := ycrdt.NewYXmlElement("paragraph")
			root.Push(ycrdt.ArrayAny{p})
			x := ycrdt.NewYXmlText()
			p.Insert(0, ycrdt.ArrayAny{x})
			x.Insert(0, "not unformatted", ycrdt.MakeObject("unsupported", ycrdt.Object{}))
		}, 10, false, ErrSavedContent},
		{"empty list is not one valid empty memo", func(root *ycrdt.YXmlFragment) {
			root.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("orderedList")})
		}, 10, false, ErrSavedContent},
		{"invalid table row", func(root *ycrdt.YXmlFragment) {
			table := ycrdt.NewYXmlElement("table")
			root.Push(ycrdt.ArrayAny{table})
			table.Insert(0, ycrdt.ArrayAny{ycrdt.NewYXmlElement("tableCell")})
		}, 10, false, ErrSavedContent},
		{"bad iframe attribute", func(root *ycrdt.YXmlFragment) {
			iframe := ycrdt.NewYXmlElement("iframe")
			root.Push(ycrdt.ArrayAny{iframe})
			iframe.SetAttribute("src", "a\"b")
		}, 10, false, ErrSavedContent},
		{"depth", func(root *ycrdt.YXmlFragment) {
			quote := ycrdt.NewYXmlElement("blockquote")
			root.Insert(0, ycrdt.ArrayAny{quote})
			quote.Insert(0, ycrdt.ArrayAny{ycrdt.NewYXmlElement("paragraph")})
		}, 1, false, ErrSavedContent},
		{"canceled", func(*ycrdt.YXmlFragment) {}, 10, true, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			doc := ycrdt.NewDoc("memo-limits")
			defer doc.Destroy()
			tt.setup(doc.GetXMLFragment(memoRoot))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			got, err := serializeMemoMarkdown(ctx, doc, tt.depth)
			if !errors.Is(err, tt.want) || got != "" {
				t.Fatalf("got %q, %v; want no bytes and %v", got, err, tt.want)
			}
		})
	}
}

func TestMemoMarkdownRendersUnderlinedTextAndReturnsImageID(t *testing.T) {
	file := uuid.New()
	doc := ycrdt.NewDoc("memo-image")
	defer doc.Destroy()
	paragraph := ycrdt.NewYXmlElement("paragraph")
	doc.GetXMLFragment(memoRoot).Push(ycrdt.ArrayAny{paragraph})
	text := ycrdt.NewYXmlText()
	paragraph.Push(ycrdt.ArrayAny{text})
	text.Insert(0, "plain ", ycrdt.MakeObject("underline", ycrdt.Object{}))
	text.Insert(6, "bold", ycrdt.MakeObject("bold", ycrdt.Object{}, "underline", ycrdt.Object{}))
	image := ycrdt.NewYXmlElement("image")
	paragraph.Push(ycrdt.ArrayAny{image})
	image.SetAttribute("src", file.String())
	image.SetAttribute("alt", "diagram")
	var found []string
	markdown, err := renderSavedMemo(t.Context(), doc, func(src string) { found = append(found, src) })
	if want := "plain **bold**![diagram](/api/files/" + file.String() + ")"; err != nil || markdown != want {
		t.Fatalf("got %q, %v; want %q", markdown, err, want)
	}
	if len(found) != 1 || found[0] != file.String() {
		t.Fatalf("renderer returned %v", found)
	}
	if got := image.GetAttribute("src"); got != file.String() {
		t.Fatalf("renderer changed the source to %v", got)
	}
}
