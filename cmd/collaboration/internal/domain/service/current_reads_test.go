package service

import (
	"strings"
	"testing"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

func memoParagraph(doc *ycrdt.Doc, text string) {
	paragraph, run := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
	doc.GetXMLFragment(memoRoot).Push(ycrdt.ArrayAny{paragraph})
	paragraph.Push(ycrdt.ArrayAny{run})
	run.Insert(0, text, ycrdt.Object{})
}

// TestCurrentReadsTheOpenRoomElseTheCheckpointWithoutOpeningOne: a PDF or HTML read takes an open room's state, else the saved
// checkpoint, and never opens a room.
func TestCurrentReadsTheOpenRoomElseTheCheckpointWithoutOpeningOne(t *testing.T) {
	ctx, deps := t.Context(), newTestDeps()
	deps.PreviewCheckpoint = deps.store
	manager := NewManager(ctx, deps.Deps, RoomConfig{SaveDebounce: time.Hour}, nil, zap.NewNop())
	t.Cleanup(manager.Close)
	save := func(kind model.ContentType, update []byte) model.DocumentID {
		id := model.DocumentID(uuid.NewString())
		_, err := deps.store.SaveCheckpoint(ctx, persistence.SaveCheckpointRequest{DocumentID: backend.DocumentID(id),
			Encoding: persistence.EncodingV2, Update: update, StateVector: []byte("sv")})
		require.NoError(t, err)
		require.NoError(t, deps.meta.Save(ctx, model.Metadata{ID: id, ContentType: kind, ContentPointer: string(id)}))
		return id
	}
	seed := ycrdt.NewDoc("saved")
	memoParagraph(seed, "saved text")
	update, err := ycrdt.EncodeStateAsUpdateV2(seed, nil)
	require.NoError(t, err)
	saved := save(model.ContentTypeMemo, update)
	html, err := manager.MemoHTML(ctx, saved)
	require.NoError(t, err)
	require.Equal(t, "<p>saved text</p>", string(html))
	require.Zero(t, manager.RoomCount(), "a cold read opens no room")
	_, err = manager.WhiteboardPDF(ctx, saved)
	require.ErrorIs(t, err, model.ErrNotFound, "a memo is no whiteboard")
	_, err = manager.MemoHTML(ctx, save(model.ContentTypeMemo, []byte("not yjs")))
	require.ErrorIs(t, err, ErrSavedContent)
	_, err = manager.WhiteboardPDF(ctx, save(model.ContentTypeWhiteboard, []byte("not yjs")))
	require.ErrorIs(t, err, ErrSavedContent)
	// No memo budget: a 1.5 MB memo, over the 1,000,000 bytes once refused, renders.
	large := ycrdt.NewDoc("large")
	memoParagraph(large, strings.Repeat("y", 1_500_000))
	largeUpdate, err := ycrdt.EncodeStateAsUpdateV2(large, nil)
	require.NoError(t, err)
	require.Greater(t, len(largeUpdate), 1_000_000)
	html, err = manager.MemoHTML(ctx, save(model.ContentTypeMemo, largeUpdate))
	require.NoError(t, err)
	require.Len(t, html, len("<p></p>")+1_500_000)

	live := model.DocumentID(uuid.NewString())
	writer := newFakeClient(t)
	// Never saved: no content pointer, so an empty document, as a fresh room gives, and no room opens for it. A pointer whose
	// checkpoint is gone is an error, never an empty document.
	for _, kind := range []model.ContentType{model.ContentTypeMemo, model.ContentTypeWhiteboard} {
		unsaved := model.DocumentID(uuid.NewString())
		require.NoError(t, deps.meta.Save(ctx, model.Metadata{ID: unsaved, ContentType: kind}))
		lost := model.DocumentID(uuid.NewString())
		require.NoError(t, deps.meta.Save(ctx, model.Metadata{ID: lost, ContentType: kind, ContentPointer: uuid.NewString()}))
		rooms := manager.RoomCount()
		if kind == model.ContentTypeMemo {
			html, err := manager.MemoHTML(ctx, unsaved)
			require.NoError(t, err)
			require.Empty(t, string(html), "a memo never saved is empty")
			_, err = manager.MemoHTML(ctx, lost)
			require.ErrorIs(t, err, ErrSavedContent)
		} else {
			pdf, err := manager.WhiteboardPDF(ctx, unsaved)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(string(pdf), "%PDF-"), "a board never saved renders its empty scene")
			_, err = manager.WhiteboardPDF(ctx, lost)
			require.ErrorIs(t, err, ErrSavedContent)
		}
		require.Equal(t, rooms, manager.RoomCount(), "no room opens for a cold read")
	}

	writer.join(manager, live, model.ContentTypeMemo)
	writer.observeUpdates()
	writer.withDoc(func(doc *ycrdt.Doc) { memoParagraph(doc, "typed in the room") })
	require.Eventually(t, func() bool {
		html, err := manager.MemoHTML(ctx, live)
		return err == nil && strings.Contains(string(html), "<p>typed in the room</p>")
	}, time.Second, time.Millisecond, "the open room's content, never saved")
	_, err = manager.WhiteboardPDF(ctx, live)
	require.ErrorIs(t, err, model.ErrNotFound, "an open memo room is no whiteboard")

	board := model.DocumentID(uuid.NewString())
	drawer := newFakeClient(t)
	drawer.join(manager, board, model.ContentTypeWhiteboard)
	drawer.observeUpdates()
	drawer.addElement("live", map[string]any{"id": "live", "index": "a0", "type": "rectangle", "x": 0., "y": 0., "width": 80., "height": 40.,
		"opacity": 100., "strokeWidth": 1., "strokeStyle": "solid", "fillStyle": "solid", "strokeColor": "#003300",
		"backgroundColor": "#00ff00", "seed": 58.})
	require.Eventually(t, func() bool {
		pdf, err := manager.WhiteboardPDF(ctx, board)
		return err == nil && strings.HasPrefix(string(pdf), "%PDF-")
	}, 5*time.Second, 10*time.Millisecond, "the open room's scene")
	_, err = deps.storedState(ctx, string(board))
	require.Error(t, err, "rendered from the room before its first checkpoint")
}

// TestMemoHTMLIsTiptapsTags: legacy's static renderer's tag per node and mark, marks nested link outermost, an image's file id as
// its file URL, everything escaped; anything outside the schema is refused, never partly rendered.
func TestMemoHTMLIsTiptapsTags(t *testing.T) {
	doc := ycrdt.NewDoc("memo-html")
	defer doc.Destroy()
	root, file := doc.GetXMLFragment(memoRoot), uuid.New()
	heading, paragraph, rule := ycrdt.NewYXmlElement("heading"), ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlElement("horizontalRule")
	root.Push(ycrdt.ArrayAny{heading, paragraph, rule})
	heading.SetAttribute("level", 2.0)
	title, body, image := ycrdt.NewYXmlText(), ycrdt.NewYXmlText(), ycrdt.NewYXmlElement("image")
	heading.Push(ycrdt.ArrayAny{title})
	title.Insert(0, `Title <&>`, ycrdt.Object{})
	paragraph.Push(ycrdt.ArrayAny{body, image})
	body.Insert(0, "link", ycrdt.MakeObject("bold", ycrdt.Object{}, "link", ycrdt.MakeObject("href", `https://x.test/?a=1&b="2"`)))
	body.Insert(4, " under", ycrdt.MakeObject("underline", ycrdt.Object{}, "highlight", ycrdt.Object{}))
	image.SetAttribute("src", file.String())
	image.SetAttribute("alt", `a "q"`)
	image.SetAttribute("style", "position:fixed") // legacy strips styles and handlers
	image.SetAttribute("onerror", "x")
	render := func() (string, error) {
		var out strings.Builder
		err := memoHTML(&out, root.ToArray())
		return out.String(), err
	}
	html, err := render()
	require.NoError(t, err)
	require.Equal(t, `<h2 level="2">Title &lt;&amp;&gt;</h2><p><a href="https://x.test/?a=1&amp;b=&#34;2&#34;"><strong>link</strong></a>`+
		`<u><mark> under</mark></u><img alt="a &#34;q&#34;" src="/api/files/`+file.String()+`"></p><hr>`, html)

	body.Insert(0, "tinted", ycrdt.MakeObject("color", ycrdt.Object{}))
	_, err = render()
	require.ErrorIs(t, err, ErrSavedContent, "a mark outside the schema")
	body.Delete(0, 6)
	root.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("mystery")})
	_, err = render()
	require.ErrorIs(t, err, ErrSavedContent, "a node outside the schema")
	root.Delete(3, 1)
	body.InsertEmbed(0, ycrdt.Object{}, ycrdt.Object{})
	_, err = render()
	require.ErrorIs(t, err, ErrSavedContent, "an embed in text")
	body.Delete(0, 1)
	long := ycrdt.NewYXmlText()
	paragraph.Push(ycrdt.ArrayAny{long})
	long.Insert(0, strings.Repeat("x", 1_000_000), ycrdt.Object{})
	rendered, err := render()
	require.NoError(t, err, "no budget on the rendered form")
	require.Contains(t, rendered, strings.Repeat("x", 1_000_000))
}
