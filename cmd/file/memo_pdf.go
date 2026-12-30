package main

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/mgilbir/forme/layout"
	"github.com/mgilbir/forme/shape"
	"github.com/mgilbir/pdf0"
	"github.com/mgilbir/pdf0/content"
	"github.com/mgilbir/pdf0/htmlpdf"
	"github.com/mgilbir/pdf0/object"
	"github.com/mgilbir/pdf0/syntax"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

// A memo's PDF of collab's HTML of its current content, legacy's memo PDF (S:29f3090c8 memo.pdf.render.core.ts,
// memo.pdf.fonts.ts, memo.pdf.image.resolver.ts, memo.pdf.limits.ts): A4, 40 pt margins, Roboto 10 pt with Noto Emoji and Noto Sans
// Symbols 2 for what Roboto cannot set, embeds as links, the memo's own images within legacy's limits, each read at the cached size
// level its box needs (#245). forme sets a document on one
// sheet and does not paginate, so the memo is laid out on one tall sheet and each A4 page gets its part of it, its text only.

//go:embed memo-fonts/*.ttf
var memoFontFiles embed.FS

const (
	memoPageW, memoPageH, memoMargin = 595.28, 841.89, 40.0
	memoColumnW, memoColumnH         = memoPageW - 2*memoMargin, memoPageH - 2*memoMargin
	memoImages, memoImageBytes       = 20, 16 << 20
	memoDPI                          = 150       // the images' target resolution on the page (#245)
	memoSheetH, memoLine             = 1e6, 10.0 // a sheet no memo outgrows; the body text's size
)

var (
	memoCSS = fmt.Sprintf(`body{font-family:Roboto;font-size:%gpt;margin:0;overflow-wrap:anywhere} pre{white-space:pre-wrap}
mark{background:#fff59d} img{max-width:100%%;max-height:%.2fpt}`, memoLine, memoColumnH)  // a word wider than the page wraps, as pdfmake's
	memoPolicy    = layout.Policy{layout.RuleGlyphMissing: layout.Warn, layout.RuleUnsupportedScript: layout.Warn} // a box, as legacy draws
	memoHighlight = regexp.MustCompile(`==[^=\n]+==`)
	memoFonts     = sync.OnceValues(func() (memoFontSet, error) {
		var set memoFontSet
		for i, name := range []string{"Roboto-Regular", "Roboto-Medium", "Roboto-Italic", "Roboto-MediumItalic", "NotoEmoji-wght", "NotoSansSymbols2-Regular"} {
			data, err := memoFontFiles.ReadFile("memo-fonts/" + name + ".ttf")
			if err == nil {
				set[i], err = shape.Load(data)
			}
			if err != nil {
				return set, err
			}
		}
		return set, nil
	})
)

// memoFontSet is Roboto for every family, as pdfmake had no other, then Noto Emoji and Noto Sans Symbols 2 for what Roboto cannot set.
type memoFontSet [6]*shape.Face

func (s memoFontSet) Face(_ string, bold, italic bool) (*shape.Face, bool) {
	i := map[bool]int{true: 1}[bold] + map[bool]int{true: 2}[italic]
	return s[i], true
}

func (s memoFontSet) FaceFor(text string, _, _ bool) (*shape.Face, bool) {
	for _, face := range s[4:] {
		if !strings.ContainsFunc(text, func(r rune) bool { _, ok := face.GlyphID(r); return !ok && r != '\uFE0F' && r != '\u200D' }) {
			return face, true
		}
	}
	return nil, false
}

// memoImageSet is the memo's own images, read before layout, by the source the HTML names them with.
type memoImageSet map[string][]byte

func (s memoImageSet) Resolve(ref string) ([]byte, error) {
	if data, ok := s[ref]; ok {
		return data, nil
	}
	return nil, domain.ErrNotFound
}

func memoInvalid(message string) error {
	return &app.ValidationError{Message: message, Cause: app.ErrValidation}
}

// memoPrep is one memo's preparation: its own files, how to read them, and what its images have taken of legacy's limits.
type memoPrep struct {
	owned       []uuid.UUID
	open        memoOpen
	imaging     memoImaging
	images      memoImageSet
	count, size int
	origin      string
}

// memoOpen reads one of the memo's own images at the cached size level that covers the pixels need asks for its recorded size
// (app.FileDownloadService.OpenInternalImage).
type memoOpen func(ctx context.Context, id uuid.UUID, need func(width, height int) (int, int)) (app.FileDownload, app.BlobReader, error)

// memoPage is legacy's preparation of the HTML (memo.pdf.render.core.ts:88-215).
func memoPage(ctx context.Context, body []byte, owned []uuid.UUID, open memoOpen, imaging memoImaging, origin string) (string, memoImageSet, error) {
	root := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(bytes.NewReader(body), root)
	for _, node := range nodes {
		root.AppendChild(node)
	}
	prep := &memoPrep{owned: owned, open: open, imaging: imaging, images: memoImageSet{}, origin: origin}
	if err == nil {
		err = prep.walk(ctx, root, false)
	}
	var out strings.Builder
	for c := root.FirstChild; c != nil && err == nil; c = c.NextSibling {
		err = html.Render(&out, c)
	}
	return out.String(), prep.images, err
}

// walk prepares n's children: an embed becomes a link to its source, an image the memo's own file or a link, ==text== outside code
// a highlight, an empty paragraph a line.
func (p *memoPrep) walk(ctx context.Context, n *html.Node, code bool) error {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		label, err := p.element(ctx, c)
		if err != nil {
			return err
		}
		if c.Type == html.TextNode && !code {
			c = memoMarks(c)
		}
		if label != "" {
			c = memoLink(c, label, memoAttr(c, "src"))
		}
		if err := p.walk(ctx, c, code || c.Data == "code" || c.Data == "pre"); err != nil {
			return err
		}
	}
	return nil
}

// element prepares one element in place, answering the label of the link that replaces it.
func (p *memoPrep) element(ctx context.Context, c *html.Node) (string, error) {
	if c.Type != html.ElementNode {
		return "", nil
	}
	switch c.Data {
	case "iframe":
		return "Embedded content: " + memoAttr(c, "src"), nil
	case "img":
		return p.image(ctx, c)
	case "a":
		if !memoSafe(memoAttr(c, "href")) {
			c.Attr = nil // its one attribute, the target
		}
	case "p":
		if c.FirstChild == nil {
			c.AppendChild(&html.Node{Type: html.TextNode, Data: "\u00a0"})
		}
	}
	return "", nil
}

// image reads an image of the memo's own within legacy's limits, and labels any other (memo.pdf.image.resolver.ts:41-91).
func (p *memoPrep) image(ctx context.Context, c *html.Node) (string, error) {
	source := memoAttr(c, "src")
	locator, _ := fileref.ParseAsset(source, p.origin)
	id := locator.ID
	p.count++
	switch {
	case p.count > memoImages:
		return "", memoInvalid(fmt.Sprintf("Memo PDF supports at most %d images", memoImages))
	case id == uuid.Nil:
		return "Image: " + cmp.Or(memoAttr(c, "alt"), source), nil
	case !slices.Contains(p.owned, id):
		return "", memoInvalid("Memo PDF image does not belong to the memo bucket")
	}
	data, err := memoImage(ctx, p.open, p.imaging, id, &p.size)
	if errors.Is(err, errMemoUnrenderable) {
		return "Image: " + cmp.Or(memoAttr(c, "alt"), source), nil
	}
	for i := range c.Attr { // the layout reads the image by the one name its bytes are kept under
		if c.Attr[i].Key == "src" {
			c.Attr[i].Val = "/api/files/" + id.String()
		}
	}
	p.images["/api/files/"+id.String()] = data
	return "", err
}

// memoImaging is the imaging adapter's libvips, legacy's sharp for a memo's images: a header read of an image's size, and its one
// normalising chain.
type memoImaging interface {
	MeasureDims(ctx context.Context, src io.Reader, mime string) (int, int, error)
	FlattenedJPEG(ctx context.Context, src []byte, edge, quality int) ([]byte, error)
}

var errMemoUnrenderable = errors.New("memo image cannot be rendered")

// memoImageNeed is the pixels a width × height image needs on the page: fitted inside the text column, which bounds its box
// (memoCSS), at memoDPI. An image of unknown size needs none.
func memoImageNeed(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return 0, 0
	}
	scale := min(memoColumnW/float64(width), memoColumnH/float64(height)) * memoDPI / 72
	return int(math.Ceil(float64(width) * scale)), int(math.Ceil(float64(height) * scale))
}

// memoImage normalises one of the memo's images as legacy did (memo.pdf.image.resolver.ts:56-88), from the smallest cached size
// level that covers its box at memoDPI, else its original, with no limit on the stored size (#245): the adapter's one chain fits
// it to that box, those JPEG bytes counted against 16 MiB together. An image libvips cannot read is legacy's labelled link; a
// build without libvips answers UNAVAILABLE, as signing does there.
func memoImage(ctx context.Context, open memoOpen, imaging memoImaging, id uuid.UUID, size *int) ([]byte, error) {
	if imaging == nil {
		return nil, fmt.Errorf("memo PDF images: no imaging in this build: %w", domain.ErrUnavailable)
	}
	file, blob, err := open(ctx, id, memoImageNeed)
	if err != nil {
		return nil, err
	}
	defer func() { _ = blob.Close() }()
	var read io.Reader = blob
	if file.SizeLevel == "" {
		read = app.NewVerifiedFileReader(blob, file.Hash, file.Size) // a warm cache hit is not checked by its open
	}
	source, err := io.ReadAll(read)
	if err != nil {
		return nil, err
	}
	width, height, err := imaging.MeasureDims(ctx, bytes.NewReader(source), "")
	var normalised []byte
	if err == nil {
		needWidth, needHeight := memoImageNeed(width, height)
		normalised, err = imaging.FlattenedJPEG(ctx, source, max(needWidth, needHeight), 80)
	}
	if err != nil {
		return nil, cmp.Or(ctx.Err(), errMemoUnrenderable)
	}
	if *size += len(normalised); *size > memoImageBytes {
		return nil, memoInvalid("Memo PDF images exceed the 16 MiB normalized size limit")
	}
	return normalised, nil
}

func memoAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func memoSafe(target string) bool {
	u, err := url.Parse(target)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// memoLink replaces n with its label, a link where the target is a web address.
func memoLink(n *html.Node, label, target string) *html.Node {
	link := &html.Node{Type: html.ElementNode, Data: "span", DataAtom: atom.Span}
	if memoSafe(target) {
		link.Data, link.DataAtom, link.Attr = "a", atom.A, []html.Attribute{{Key: "href", Val: target}}
	}
	link.AppendChild(&html.Node{Type: html.TextNode, Data: label})
	n.Parent.InsertBefore(link, n)
	n.Parent.RemoveChild(n)
	return link
}

// memoMarks highlights each ==text== of a text node, its remaining text left in the node.
func memoMarks(n *html.Node) *html.Node {
	text, from := n.Data, 0
	for _, at := range memoHighlight.FindAllStringIndex(text, -1) {
		mark := &html.Node{Type: html.ElementNode, Data: "mark", DataAtom: atom.Mark}
		mark.AppendChild(&html.Node{Type: html.TextNode, Data: text[at[0]+2 : at[1]-2]})
		n.Parent.InsertBefore(&html.Node{Type: html.TextNode, Data: text[from:at[0]]}, n)
		n.Parent.InsertBefore(mark, n)
		from = at[1]
	}
	n.Data = text[from:]
	return n
}

// memoPDF lays the page out once at scale 1 on an A4-wide sheet taller than any memo, then gives each A4 page its own stream: the
// sheet's groups that page shows, under its offset and a clip, over the sheet's one set of resources. A cut falls between lines, so a
// text run, an image or a line-high rect is on one page only; a taller rect (a cell's background or border) repeats, clipped.
func memoPDF(ctx context.Context, page string, images memoImageSet) ([]byte, error) {
	fonts, err := memoFonts()
	if err != nil {
		return nil, err
	}
	in := htmlpdf.Input{HTML: page, CSS: []htmlpdf.Stylesheet{{Source: memoCSS}}, Fonts: fonts, Policy: memoPolicy, Resources: images}
	result, err := htmlpdf.RenderContext(ctx, in, htmlpdf.Options{Page: htmlpdf.PageSizePt(memoPageW, memoSheetH).WithMarginPt(memoMargin),
		EmbedAllFonts: true}, htmlpdf.RunLimits{})
	if err != nil {
		return nil, err
	}
	doc := result.Document
	sheet := doc.PageList()[0]
	var data []byte
	if drawn, ok := doc.Resolve(sheet.Get("Contents")).(*object.Stream); ok {
		data, err = doc.StreamData(drawn)
	}
	heads, parts, shape := memoGroups(data)
	if err = cmp.Or(err, shape); err != nil {
		return nil, fmt.Errorf("memo PDF: %w: %w", domain.ErrUnavailable, err)
	}
	end, resources, links := memoMargin, doc.Add(sheet.Get("Resources")), sheet.Get("Annots")
	for _, part := range parts {
		end = max(end, part.bot)
	}
	for a, target := memoMargin, sheet; a < end || target == sheet; target = nil { // an empty memo is one empty page
		b, shift := memoCut(parts, a), memoPageH-memoMargin-memoSheetH+a
		if target == nil {
			ref, err := doc.AddPage(pdf0.Page{Width: memoPageW, Height: memoPageH, Content: new(content.Builder).Save().Restore()})
			if err != nil {
				return nil, err
			}
			target = doc.ResolveDict(ref)
		}
		target.Set("Contents", doc.Add(object.NewStream(object.NewDictionary(), memoWindow(data, heads, parts, a, b, shift))))
		target.Set("Resources", resources)
		target.Set("MediaBox", object.Array{object.Integer(0), object.Integer(0), object.Real(memoPageW), object.Real(memoPageH)})
		target.Set("Annots", memoLinks(doc, links, a, b, shift))
		a = b
	}
	var out bytes.Buffer
	err = doc.WriteContext(ctx, &out)
	return out.Bytes(), err
}

// memoWindow is the stream of the page showing the sheet from a to b: the groups whose middle it holds and a taller rect wherever it
// reaches, inside their blocks, under the page's offset and a clip.
func memoWindow(data []byte, heads []string, parts []memoPart, a, b, shift float64) []byte {
	var body strings.Builder
	fmt.Fprintf(&body, "q 0 %.4f %.4f %.4f re W n 1 0 0 1 0 %.4f cm\n", memoPageH-memoMargin-(b-a), memoPageW, b-a, shift)
	block := -1
	for _, part := range parts {
		if middle := (part.top + part.bot) / 2; part.bot <= a || part.top >= b || part.solid && (middle < a || middle >= b) {
			continue
		}
		if part.block != block {
			body.WriteString(map[bool]string{true: "Q\n"}[block >= 0] + heads[part.block] + "\n")
			block = part.block
		}
		body.Write(append(data[part.from:part.to:part.to], '\n'))
	}
	body.WriteString(map[bool]string{true: "Q\n"}[block >= 0] + "Q\n")
	return []byte(body.String())
}

// memoCut is the end of the page that starts at a: one printable height on, moved up above any text, image or line-high rect it
// would cut, unless that leaves the page empty.
func memoCut(parts []memoPart, a float64) float64 {
	b := a + memoColumnH
	for moved := true; moved; {
		moved = false
		for _, part := range parts {
			if part.solid && part.top < b && part.bot > b && part.top > a {
				b, moved = part.top, true
			}
		}
	}
	return b
}

// memoLinks are the sheet's link annotations whose top a page shows, moved onto it.
func memoLinks(doc *pdf0.Document, links object.Object, a, b, shift float64) (mine object.Array) {
	all, _ := doc.Resolve(links).(object.Array)
	for _, ref := range all {
		link := doc.ResolveDict(ref)
		rect, _ := link.Get("Rect").(object.Array)
		if top := memoSheetH - memoNumber(rect, 3); len(rect) == 4 && top >= a && top < b {
			link.Set("Rect", object.Array{rect[0], object.Real(memoNumber(rect, 1) + shift), rect[2], object.Real(memoNumber(rect, 3) + shift)})
			mine = append(mine, ref)
		}
	}
	return mine
}

func memoNumber(a object.Array, i int) float64 {
	if i >= len(a) {
		return 0
	}
	r, _ := a[i].(object.Real)
	n, _ := a[i].(object.Integer)
	return float64(r) + float64(n)
}

var errMemoShape, memoNesting = errors.New("unexpected operator"), map[string]int{"q": 1, "Q": -1}

// memoOps is the one shape the partition is right for, pdf0 v0.9.1's htmlpdf page stream: blocks of q, one cm and q..Q groups, each a
// filled rect, a text run or an image. Keyed by depth and operator: the operand count (-1: any) and what the partition reads.
var memoOps = map[string]struct {
	operands int
	read     func(*memoReader)
}{
	"0 q": {0, func(r *memoReader) { r.heads, r.start, r.cm = append(r.heads, "q"), r.from, nil }},
	"1 cm": {6, func(r *memoReader) {
		r.cm, r.heads[len(r.heads)-1] = slices.Clone(r.nums), string(r.data[r.start:r.to])
	}},
	"1 q": {0, func(r *memoReader) {
		r.part = memoPart{from: r.from, block: len(r.heads) - 1, top: math.Inf(1), bot: math.Inf(-1)}
	}},
	"2 Q": {0, func(r *memoReader) { r.part.to = r.to; r.parts = append(r.parts, r.part) }},
	"2 re": {4, func(r *memoReader) {
		r.place(r.nums[1], r.nums[1]+r.nums[3], math.Abs(r.nums[3]*r.cm[3]) <= 3*memoLine)
	}},
	"2 Tf": {1, func(r *memoReader) { r.size = r.nums[0] }},
	"2 Tm": {6, func(r *memoReader) { r.place(r.nums[5]-0.95*r.size, r.nums[5]+0.25*r.size, true) }},
	"2 cm": {6, func(r *memoReader) { r.place(r.nums[5], r.nums[5]+r.nums[3], true) }},
	"1 Q":  {0, nil}, "2 f": {0, nil}, "2 rg": {-1, nil}, "2 RG": {-1, nil}, "2 g": {-1, nil}, "2 G": {-1, nil}, "2 gs": {-1, nil},
	"2 BT": {0, nil}, "2 ET": {0, nil}, "2 Tj": {-1, nil}, "2 TJ": {-1, nil}, "2 BDC": {-1, nil}, "2 EMC": {0, nil}, "2 Do": {-1, nil},
}

// memoPart is a group of the sheet's stream: its bytes, its block, the distance from the sheet's top it covers, and whether a cut may
// not split it.
type memoPart struct {
	from, to, block int
	top, bot        float64
	solid           bool
}

// memoReader is the partition's reading of the sheet's stream.
type memoReader struct {
	data                   []byte
	heads                  []string
	parts                  []memoPart
	part                   memoPart
	nums, cm               []float64
	size                   float64
	start, from, to, depth int
}

// place widens the group over block-space y from y0 to y1, as distance from the sheet's top.
func (r *memoReader) place(y0, y1 float64, solid bool) {
	d0, d1 := memoSheetH-(r.cm[3]*y0+r.cm[5]), memoSheetH-(r.cm[3]*y1+r.cm[5])
	r.part.top, r.part.bot, r.part.solid = min(r.part.top, d0, d1), max(r.part.bot, d0, d1), r.part.solid || solid
}

// memoGroups reads the sheet's stream with pdf0's lexer, an operator being the word the lexer does not know; anything outside memoOps
// is an error, never a best-effort partition.
func memoGroups(data []byte) ([]string, []memoPart, error) {
	r, lexer := &memoReader{data: data}, syntax.NewLexer(data)
	for {
		r.from = int(lexer.Position())
		token, unknown := lexer.NextToken()
		if unknown == nil && token.Type == syntax.TokenEOF {
			return r.heads, r.parts, nil
		} else if unknown == nil {
			if number, _, ok := syntax.ParseNumber(token.Value); ok && token.Type != syntax.TokenString {
				r.nums = append(r.nums, number)
			}
			continue
		}
		r.to = int(lexer.Position())
		key := fmt.Sprint(r.depth, " ", string(bytes.TrimSpace(data[r.from:r.to])))
		op, known := memoOps[key]
		if !known || op.operands >= 0 && len(r.nums) != op.operands || key == "1 q" && r.cm == nil {
			return nil, nil, fmt.Errorf("%w %q", errMemoShape, key)
		}
		if op.read != nil {
			op.read(r)
		}
		r.depth += memoNesting[key[2:]]
		r.nums = r.nums[:0]
	}
}
