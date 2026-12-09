package service

import (
	"context"
	"errors"
	"html"
	"regexp"
	"slices"
	"strings"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// MemoHTMLLimit is legacy's memo PDF budget, on the editor content and on its rendered form (yjs.state.to.tiptap.html.ts:8-22).
const MemoHTMLLimit = 1_000_000

// ErrMemoTooLarge is legacy's refusal of a memo over that budget.
var ErrMemoTooLarge = errors.New("memo PDF supports at most 1,000,000 bytes of memo editor content")

// The tags legacy's Tiptap renderer gives each node and mark (memo.extensions.ts: StarterKit, Image, Link, Highlight, Iframe, Table);
// marks nest in schema order, link (priority 1000) outermost.
var (
	memoNodeTags = map[string]string{"paragraph": "p", "heading1": "h1", "heading2": "h2", "heading3": "h3", "heading4": "h4",
		"heading5": "h5", "heading6": "h6", "codeBlock": "pre", "bulletList": "ul", "orderedList": "ol", "listItem": "li",
		"blockquote": "blockquote", "horizontalRule": "hr", "hardBreak": "br", "image": "img", "iframe": "iframe", "table": "table",
		"tableRow": "tr", "tableHeader": "th", "tableCell": "td"}
	memoVoid     = map[string]bool{"hr": true, "br": true, "img": true}
	memoMarkTags = [...]string{"link", "a", "bold", "strong", "code", "code", "italic", "em", "strike", "s", "underline", "u", "highlight", "mark"}
	memoAttrName = regexp.MustCompile(`^[a-z][a-zA-Z-]*$`)
)

// MemoHTML renders a memo's current content as legacy's Tiptap static renderer does: one walk, text and attributes escaped.
func (m *Manager) MemoHTML(ctx context.Context, id model.DocumentID) ([]byte, error) {
	_, update, err := m.current(ctx, id, model.ContentTypeMemo)
	if err == nil && len(update) > MemoHTMLLimit {
		err = ErrMemoTooLarge
	}
	if err != nil {
		return nil, err
	}
	doc, err := decodeProjection(ctx, id, update)
	if err != nil {
		return nil, err
	}
	defer doc.Destroy()
	var out strings.Builder
	if err := memoHTML(&out, doc.GetXMLFragment(memoRoot).ToArray()); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
}

func memoHTML(out *strings.Builder, nodes ycrdt.ArrayAny) error {
	for _, node := range nodes {
		switch n := node.(type) {
		case *ycrdt.YXmlText:
			for _, op := range n.ToDelta(nil, nil, nil) {
				if err := memoText(out, op); err != nil {
					return err
				}
			}
		case *ycrdt.YXmlElement:
			attrs, key := n.GetAttributes(), n.NodeName
			if key == "heading" {
				key += memoAttribute(attrs, "level", "1") // Tiptap's default level
			}
			tag := memoNodeTags[key]
			if tag == "" {
				return ErrSavedContent
			}
			out.WriteString("<" + tag)
			memoAttributes(out, attrs)
			out.WriteString(">")
			if !memoVoid[tag] {
				if err := memoHTML(out, n.ToArray()); err != nil {
					return err
				}
				out.WriteString("</" + tag + ">")
			}
		default:
			return ErrSavedContent
		}
		if out.Len() > MemoHTMLLimit {
			return ErrMemoTooLarge
		}
	}
	return nil
}

// memoText is one run of text inside its marks.
func memoText(out *strings.Builder, op ycrdt.EventOperator) error {
	if op.GetKind() != ycrdt.EventOperatorInsertText {
		return ErrSavedContent
	}
	var marks [len(memoMarkTags) / 2]any
	for _, key := range op.Attributes.Keys() {
		i := slices.Index(memoMarkTags[:], memoMarkSuffix.ReplaceAllString(key, ""))
		if i < 0 || i%2 != 0 {
			return ErrSavedContent
		}
		marks[i/2] = op.Attributes.GetOr(key)
	}
	for i, mark := range marks {
		if mark != nil {
			out.WriteString("<" + memoMarkTags[2*i+1])
			if link, ok := mark.(ycrdt.Object); ok && i == 0 {
				out.WriteString(` href="` + html.EscapeString(memoAttribute(link, "href", "")) + `"`)
			}
			out.WriteString(">")
		}
	}
	out.WriteString(html.EscapeString(op.InsertText))
	for i := len(marks) - 1; i >= 0; i-- {
		if marks[i] != nil {
			out.WriteString("</" + memoMarkTags[2*i+1] + ">")
		}
	}
	return nil
}

// memoAttributes writes a node's attributes, an image's file id as its file URL.
func memoAttributes(out *strings.Builder, attrs ycrdt.Object) {
	for _, key := range slices.Sorted(slices.Values(attrs.Keys())) {
		value := memoAttribute(attrs, key, "")
		if id, err := uuid.Parse(value); key == "src" && err == nil && id != uuid.Nil {
			value = "/api/files/" + id.String()
		}
		if value != "" && memoAttrName.MatchString(key) && key != "style" && !strings.HasPrefix(key, "on") { // legacy strips them
			out.WriteString(" " + key + `="` + html.EscapeString(value) + `"`)
		}
	}
}
