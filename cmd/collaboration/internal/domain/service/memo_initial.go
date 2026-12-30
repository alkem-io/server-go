package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	extrast "github.com/yuin/goldmark/v2/extension/ast"
	"github.com/yuin/goldmark/v2/parser"
)

var (
	ErrInitialMarkdown = errors.New("initial Markdown exceeds the memo content limits")
	memoStrong         = regexp.MustCompile(`<strong>(.*?)</strong>`)
	memoBreak          = regexp.MustCompile(`<br\s*/?>(\r?\n)?`)
	memoTableDelimiter = regexp.MustCompile(`(?m)^\s*\|(\s*[-:]+\s*\|)+\s*$`)
)

func EncodeMemoMarkdown(ctx context.Context, markdown string, maxBytes int) ([]byte, error) {
	if !withinDocBytes(len(markdown), maxBytes) {
		return nil, ErrInitialMarkdown
	}
	markdown = memoStrong.ReplaceAllString(markdown, "**$1**")
	if !memoTableDelimiter.MatchString(markdown) {
		markdown = memoBreak.ReplaceAllString(markdown, "\n\n"+memoBlankLine+"\n\n")
	}
	source := []byte(markdown)
	tree := parser.New(parser.WithExtensions(extension.NewTableParser(), extension.NewStrikethroughParser())).Parse(source)
	memo := memoMarkdown{ctx: ctx, maxDepth: memoNestingDepth}
	doc := ycrdt.NewDoc("")
	defer doc.Destroy()
	root := doc.GetXMLFragment(memoRoot)
	var err error
	doc.Transact(func(*ycrdt.Transaction) {
		err = memo.seedChildren(root, tree, source, ycrdt.MakeObject(), 1)
	}, nil)
	if errors.Is(err, ErrSavedContent) {
		return nil, fmt.Errorf("%w: %w", ErrInitialMarkdown, err)
	}
	if err != nil {
		return nil, err
	}
	if root.GetLength() == 0 {
		root.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("paragraph")})
	}
	update, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
	if !withinDocBytes(len(update), maxBytes) {
		return nil, ErrInitialMarkdown
	}
	return update, err
}

func (m *memoMarkdown) seedChildren(out *ycrdt.YXmlFragment, parent ast.Node, source []byte, marks ycrdt.Object, depth int) error {
	for node := parent.FirstChild(); node != nil; node = node.NextSibling() {
		if err := m.visit(depth); err != nil {
			return err
		}
		if name, attrs := memoSeedMark(node, source); name != "" {
			inner := marks.ShallowClone()
			inner.Set(name, attrs)
			if err := m.seedChildren(out, node, source, inner, depth+1); err != nil {
				return err
			}
			continue
		}
		if err := m.seedNode(out, node, source, marks, depth); err != nil {
			return err
		}
	}
	return nil
}

func memoSeedMark(node ast.Node, source []byte) (string, ycrdt.Object) {
	switch n := node.(type) {
	case *ast.Strong:
		return "bold", ycrdt.Object{}
	case *ast.Emphasis:
		return "italic", ycrdt.Object{}
	case *extrast.Strikethrough:
		return "strike", ycrdt.Object{}
	case *ast.Link:
		return "link", memoSeedLink(n.Destination.Value(source), n.Title.Value(source))
	}
	return "", ycrdt.Object{}
}

func memoSeedLink(href, title string) ycrdt.Object {
	return ycrdt.MakeObject("href", href, "title", title, "target", "_blank", "rel", "noopener noreferrer nofollow")
}

func memoSeedText(out *ycrdt.YXmlFragment, body string, marks ycrdt.Object) {
	if length := out.GetLength(); length > 0 {
		if text, ok := out.Get(length - 1).(*ycrdt.YXmlText); ok {
			text.Insert(text.Length(), body, marks)
			return
		}
	}
	text := ycrdt.NewYXmlText()
	out.Push(ycrdt.ArrayAny{text})
	text.Insert(0, body, marks)
}

var memoSeedElements = map[ast.NodeKind]string{
	ast.KindParagraph: "paragraph", ast.KindHeading: "heading",
	ast.KindBlockquote: "blockquote", ast.KindList: "bulletList", ast.KindListItem: "listItem",
	ast.KindThematicBreak: "horizontalRule", ast.KindCodeBlock: "codeBlock", ast.KindImage: "image",
	extrast.KindTable: "table", extrast.KindTableHeader: "tableRow", extrast.KindTableRow: "tableRow",
	extrast.KindTableCell: "tableCell",
}

func (m *memoMarkdown) seedNode(out *ycrdt.YXmlFragment, node ast.Node, source []byte, marks ycrdt.Object, depth int) error {
	switch n := node.(type) {
	case *ast.Text:
		value := n.Value.Value(source)
		if n.SoftLineBreak() {
			value += " "
		}
		memoSeedText(out, value, marks)
		if n.HardLineBreak() {
			out.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("hardBreak")})
		}
	case *ast.CodeSpan:
		code := marks.ShallowClone()
		code.Set("code", ycrdt.Object{})
		memoSeedText(out, n.Value.Value(source), code)
	case *ast.AutoLink:
		link := marks.ShallowClone()
		link.Set("link", memoSeedLink(n.Destination.Value(source), ""))
		memoSeedText(out, n.Label.Value(source), link)
	case *ast.RawHTML:
		text := n.Value.Value(source)
		if !memoBreak.MatchString(text) {
			memoSeedText(out, text, marks)
		} else if n.Parent().Kind() != extrast.KindTableCell {
			out.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("hardBreak")})
		}
	case *ast.HTMLBlock:
		paragraph := ycrdt.NewYXmlElement("paragraph")
		out.Push(ycrdt.ArrayAny{paragraph})
		memoSeedText(&paragraph.YXmlFragment, n.Value.Str(source), marks)
	case *ast.LinkReferenceDefinition:
		return nil
	case *extrast.TableBody:
		return m.seedChildren(out, node, source, marks, depth+1)
	default:
		return m.seedElement(out, node, source, marks, depth)
	}
	return nil
}

func (m *memoMarkdown) seedElement(out *ycrdt.YXmlFragment, node ast.Node, source []byte, marks ycrdt.Object, depth int) error {
	name := memoSeedElements[node.Kind()]
	if name == "" {
		return ErrSavedContent
	}
	if list, ok := node.(*ast.List); ok && list.IsOrdered() {
		name = "orderedList"
	}
	if name == "tableCell" && node.Parent().Kind() == extrast.KindTableHeader {
		name = "tableHeader"
	}
	element := ycrdt.NewYXmlElement(name)
	out.Push(ycrdt.ArrayAny{element})
	switch n := node.(type) {
	case *ast.Heading:
		element.SetAttribute("level", n.Level)
	case *ast.List:
		if name == "orderedList" {
			element.SetAttribute("start", n.Start)
		}
	case *ast.CodeBlock:
		if lang := n.Info.Value(source); lang != "" {
			element.SetAttribute("language", lang)
		}
		memoSeedText(&element.YXmlFragment, strings.TrimSuffix(n.Value.Str(source), "\n"), marks)
	case *ast.Image:
		element.SetAttribute("src", n.Destination.Value(source))
		element.SetAttribute("alt", memoSeedImageAlt(n, source))
		element.SetAttribute("title", n.Title.Value(source))
		return nil
	case *extrast.TableCell:
		paragraph := ycrdt.NewYXmlElement("paragraph")
		element.Push(ycrdt.ArrayAny{paragraph})
		return m.seedChildren(&paragraph.YXmlFragment, n, source, marks, depth+1)
	}
	if name == "listItem" && !ast.IsParagraph(node.FirstChild()) {
		element.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("paragraph")})
	}
	return m.seedChildren(&element.YXmlFragment, node, source, marks, depth+1)
}

func memoSeedImageAlt(image *ast.Image, source []byte) string {
	var alt strings.Builder
	_ = ast.Walk(image, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if text, ok := node.(*ast.Text); entering && ok {
			alt.WriteString(text.Value.Value(source))
			if text.SoftLineBreak() || text.HardLineBreak() {
				alt.WriteByte('\n')
			}
		}
		return ast.WalkContinue, nil
	})
	return alt.String()
}
