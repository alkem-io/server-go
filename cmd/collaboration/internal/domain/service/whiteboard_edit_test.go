package service

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
)

func TestWhiteboardSceneReadsTheActiveRoomWithoutSaving(t *testing.T) {
	id := uuid.New()
	document := model.DocumentID(id.String())
	deps := newTestDeps()
	manager := NewManager(t.Context(), deps.Deps, RoomConfig{SaveDebounce: time.Hour}, nil, zap.NewNop())
	t.Cleanup(manager.Close)
	client := newFakeClient(t)
	client.join(manager, document, model.ContentTypeWhiteboard)
	client.observeUpdates()
	client.addElement("live", map[string]any{"index": "a1", "type": "rectangle", "text": "changed in room"})
	client.addElement("line", map[string]any{"index": "a0", "type": "line", "width": 12.0, "height": 4.0})
	client.addElement("gone", map[string]any{"index": "a2", "type": "text", "isDeleted": true})
	client.withDoc(func(doc *ycrdt.Doc) {
		element := doc.GetMap("elements").Get("live").(*ycrdt.YMap)
		bindings := ycrdt.NewYMap(nil)
		element.Set("boundElements", bindings)
		bindings.Set("label-a", "text")
		bindings.Set("label-b", "text")
		doc.GetMap("files").Set("asset", "https://example.test/asset")
	})
	var scene WhiteboardScene
	require.Eventually(t, func() bool {
		var outcome string
		scene, outcome = manager.ReadWhiteboardScene(t.Context(), id)
		_, asset := scene.Files.Get("asset")
		return outcome == "" && len(scene.Elements) == 2 && asset
	}, time.Second, time.Millisecond)
	require.Equal(t, "line", scene.Elements[0].GetOrNull("id"))
	require.Equal(t, "live", scene.Elements[1].GetOrNull("id"))
	require.Equal(t, "changed in room", scene.Elements[1].GetOrNull("text"))
	require.Equal(t, []map[string]any{{"id": "label-a", "type": "text"}}, scene.Elements[1].GetOrNull("boundElements"))
	require.Equal(t, "https://example.test/asset", scene.Files.GetOrNull("asset"))
	_, err := deps.storedState(t.Context(), string(document))
	require.Error(t, err, "the room changed before its first checkpoint")
	readText := NewWhiteboardTextReader(deps.Metadata, deps.Checkpoint, defaultMaxDocBytes)
	_, err = readText(t.Context(), document)
	require.ErrorIs(t, err, ErrSavedContent, "unsaved live edits never enter the searchable text")
}

func TestWhiteboardEditUsesLiveRoomAndCheckpoint(t *testing.T) {
	id, actor := uuid.New(), uuid.New()
	document := model.DocumentID(id.String())
	deps := newTestDeps()
	attribution := make(chan []uuid.UUID, 4)
	deps.Contributor = contributorFunc(func(_ context.Context, doc model.DocumentID, actors []uuid.UUID) error {
		if doc == document {
			attribution <- actors
		}
		return nil
	})
	manager := NewManager(t.Context(), deps.Deps, RoomConfig{IdleTimeout: time.Second, ContributionWindow: time.Second}, nil, zap.NewNop())
	t.Cleanup(manager.Close)
	viewer := newFakeClient(t)
	viewer.join(manager, document, model.ContentTypeWhiteboard)

	shape, text, width := "diamond", "persistent text", 200.5
	results := manager.EditWhiteboard(t.Context(), id, WhiteboardEdit{Actor: actor, Operations: []WhiteboardOperation{
		{Op: "addShape", Shape: &shape, Width: &width},
		{Op: "addText", Text: &text},
	}})
	require.Equal(t, WhiteboardEditSuccess, results.Outcome)
	require.Len(t, results.AddedElementIDs, 2)
	from, to := results.AddedElementIDs[0], results.AddedElementIDs[1]
	require.True(t, viewer.hasElement(string(from)))
	require.True(t, viewer.hasElement(string(to)))

	label := "linked"
	results = manager.EditWhiteboard(t.Context(), id, WhiteboardEdit{Actor: actor, Operations: []WhiteboardOperation{
		{Op: "connect", FromID: &from, ToID: &to, ArrowLabel: &label},
		{Op: "setText", ElementID: &from, Text: &text},
		{Op: "remove", ElementID: &to},
	}})
	require.Equal(t, WhiteboardEditSuccess, results.Outcome)
	require.Len(t, results.AddedElementIDs, 3)
	arrow := results.AddedElementIDs[0]
	checkpoint, err := deps.storedState(t.Context(), id.String())
	require.NoError(t, err)
	saved := ycrdt.NewDoc("mcp-saved")
	defer saved.Destroy()
	require.NoError(t, ycrdt.ApplyUpdateV2(saved, checkpoint, nil))
	scene := saved.GetMap("elements")
	link, ok := scene.Get(string(arrow)).(*ycrdt.YMap)
	require.True(t, ok)
	require.Equal(t, 100.25, number(link.Get("x")), "connector uses the stored fractional shape width")
	require.Equal(t, ycrdt.NullType{}, link.Get("endBinding"))
	start, ok := link.Get("startBinding").(ycrdt.Object)
	require.True(t, ok)
	require.Equal(t, string(from), start.GetOr("elementId"))
	require.Equal(t, ycrdt.ArrayAny{.5001, .5001}, start.GetOr("fixedPoint"))
	shapeNode, ok := scene.Get(string(from)).(*ycrdt.YMap)
	require.True(t, ok)
	bound, ok := shapeNode.Get("boundElements").(*ycrdt.YMap)
	require.True(t, ok)
	require.Equal(t, "arrow", bound.Get(string(arrow)))
	require.Equal(t, "text", bound.Get(string(results.AddedElementIDs[2])))

	readText := NewWhiteboardTextReader(deps.Metadata, deps.Checkpoint, defaultMaxDocBytes)
	indexed, err := readText(t.Context(), document)
	require.NoError(t, err)
	require.Contains(t, indexed, label)
	require.Contains(t, indexed, text)
	require.Equal(t, 1, strings.Count(indexed, text), "the deleted text shape is excluded")

	missing := WhiteboardElementID("missing")
	refused := manager.EditWhiteboard(t.Context(), id, WhiteboardEdit{Actor: actor, Operations: []WhiteboardOperation{
		{Op: "addShape", Shape: &shape},
		{Op: "remove", ElementID: &missing},
	}})
	require.Equal(t, "invalid", refused.Outcome)
	still, err := deps.storedState(t.Context(), id.String())
	require.NoError(t, err)
	require.Equal(t, checkpoint, still)
	select {
	case stamped := <-attribution:
		require.Equal(t, []uuid.UUID{actor}, stamped)
	case <-time.After(4 * time.Second):
		t.Fatal("no contribution recorded for the MCP editor")
	}
}

type failingWhiteboardCheckpoint struct {
	persistence.CheckpointStore
}

func (failingWhiteboardCheckpoint) SaveCheckpoint(context.Context, persistence.SaveCheckpointRequest) (persistence.Revision, error) {
	return 0, errors.New("fixture checkpoint unavailable")
}

func TestWhiteboardEditReportsIndeterminateOnSaveError(t *testing.T) {
	id := uuid.New()
	deps := newTestDeps()
	deps.Checkpoint = failingWhiteboardCheckpoint{deps.Checkpoint}
	manager := NewManager(t.Context(), deps.Deps, RoomConfig{IdleTimeout: time.Hour}, nil, zap.NewNop())
	t.Cleanup(manager.Close)
	require.NoError(t, manager.PreRegister(t.Context(), model.Metadata{ID: model.DocumentID(id.String()), ContentType: model.ContentTypeWhiteboard}))
	shape := "ellipse"
	result := manager.EditWhiteboard(t.Context(), id, WhiteboardEdit{Actor: uuid.New(), Operations: []WhiteboardOperation{
		{Op: "addShape", Shape: &shape},
	}})
	require.Equal(t, WhiteboardEditIndeterminate, result.Outcome)
	require.Empty(t, result.AddedElementIDs)
}

func TestWhiteboardEditPlacesBelowRenderedRotation(t *testing.T) {
	doc := ycrdt.NewDoc("mcp-layout")
	defer doc.Destroy()
	addElement(doc, "original-box", map[string]any{
		"id": "original-box", "type": "rectangle", "index": "a0",
		"x": 0.0, "y": 0.0, "width": 200.0, "height": 100.0, "angle": math.Pi / 2,
	})
	shape := "rectangle"
	result := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{{Op: "addShape", Shape: &shape}})
	require.Equal(t, WhiteboardEditSuccess, result.Outcome)
	require.Len(t, result.AddedElementIDs, 1)
	added, ok := doc.GetMap("elements").Get(string(result.AddedElementIDs[0])).(*ycrdt.YMap)
	require.True(t, ok)
	require.InDelta(t, 50.0, number(added.Get("x")), 1e-10)
	require.InDelta(t, 250.0, number(added.Get("y")), 1e-10)
}

func TestWhiteboardEditMatchesNodeTextLayout(t *testing.T) {
	doc := ycrdt.NewDoc("mcp-text-layout")
	defer doc.Destroy()

	zero, width, boxWidth, boxHeight := 0.0, 75.0, 95.0, 30.0
	fixed, natural, shape, caption := "wide words fit evenly", "iiiiWW", "rectangle", "First second third"
	result := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{
		{Op: "addText", Text: &fixed, Width: &width, X: &zero, Y: &zero},
		{Op: "addText", Text: &natural, X: &zero, Y: &zero},
		{Op: "addShape", Shape: &shape, Label: &caption, Width: &boxWidth, Height: &boxHeight, X: &zero, Y: &zero},
	})
	require.Equal(t, WhiteboardEditSuccess, result.Outcome)
	require.Len(t, result.AddedElementIDs, 4)
	// Captured using prepareSemanticBatch and the Node text-metrics provider.
	for i, want := range []struct {
		text          string
		width, height float64
	}{
		{"wide\nwords\nfit\nevenly", 75, 100},
		{"iiiiWW", 50.96, 25},
		{"", 95, 85},
		{"First\nsecond\nthird", 66.30, 75},
	} {
		element, ok := doc.GetMap("elements").Get(string(result.AddedElementIDs[i])).(*ycrdt.YMap)
		require.True(t, ok)
		if want.text != "" {
			require.Equal(t, want.text, element.Get("text"))
		}
		require.InDelta(t, want.width, number(element.Get("width")), 0.25)
		require.Equal(t, want.height, number(element.Get("height")))
	}
}

func TestWhiteboardEditKeepsAnExactlyFittingWord(t *testing.T) {
	measure, err := whiteboardrender.TextMeasurer(5)
	require.NoError(t, err)
	text, _, height := textLayout("one two three", 20, 1.25, measure("one two", 20), measure)
	require.Equal(t, "one two\nthree", text)
	require.Equal(t, 50.0, height)
	text, _, height = textLayout(normalizeBoardText("first\r\n\r\nlast"), 20, 1.25, 0, measure)
	require.Equal(t, "first\n\nlast", text)
	require.Equal(t, 75.0, height)
}

func TestWhiteboardEditPreparationStopsBeforePublishingOnDeadline(t *testing.T) {
	doc := ycrdt.NewDoc("mcp-deadline")
	defer doc.Destroy()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	shape := "rectangle"
	update, result := prepareWhiteboardEdit(ctx, doc, WhiteboardEdit{Operations: []WhiteboardOperation{{Op: "addShape", Shape: &shape}}})
	require.Equal(t, "timeout-before-go", result.Outcome)
	require.Empty(t, update)
}

func TestWhiteboardEditUnknownMemoAndTombstonedBoardAreRefused(t *testing.T) {
	manager, _ := testManager(t, RoomConfig{})
	t.Cleanup(manager.Close)
	memo, deleted := uuid.New(), uuid.New()
	require.NoError(t, manager.PreRegister(t.Context(), model.Metadata{ID: model.DocumentID(memo.String()), ContentType: model.ContentTypeMemo}))
	require.NoError(t, manager.PreRegister(t.Context(), model.Metadata{ID: model.DocumentID(deleted.String()), ContentType: model.ContentTypeWhiteboard}))
	require.NoError(t, manager.CloseDeleted(t.Context(), model.DocumentID(deleted.String())))

	shape := "rectangle"
	edit := WhiteboardEdit{Actor: uuid.New(), Operations: []WhiteboardOperation{{Op: "addShape", Shape: &shape}}}
	for _, document := range []uuid.UUID{uuid.New(), memo, deleted} {
		result := manager.EditWhiteboard(t.Context(), document, edit)
		require.Equal(t, "forbidden", result.Outcome)
	}
	require.Zero(t, manager.RoomCount())
}

func TestWhiteboardEditResourceRefusalDoesNotWriteCheckpoint(t *testing.T) {
	id := uuid.New()
	cfg := DefaultRoomConfig()
	cfg.Limits.MaxDocBytes = 64
	manager, deps := testManager(t, cfg)
	t.Cleanup(manager.Close)
	require.NoError(t, manager.PreRegister(t.Context(), model.Metadata{ID: model.DocumentID(id.String()), ContentType: model.ContentTypeWhiteboard}))

	shape := "rectangle"
	edit := WhiteboardEdit{Actor: uuid.New(), Operations: []WhiteboardOperation{{Op: "addShape", Shape: &shape}}}
	result := manager.EditWhiteboard(t.Context(), id, edit)
	require.Equal(t, "resource-exhausted-before-go", result.Outcome)
	_, err := deps.storedState(t.Context(), id.String())
	require.ErrorIs(t, err, persistence.ErrNotFound)
}

func TestWhiteboardEditReflowsTextAndRepairsDeletedBindings(t *testing.T) {
	doc := ycrdt.NewDoc("mcp-bindings")
	defer doc.Destroy()

	shape, ellipse, caption := "rectangle", "ellipse", "First second third"
	size, width, x, y := 8.0, 40.0, 0.0, 0.0
	first := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{
		{Op: "addShape", Shape: &shape},
		{Op: "addShape", Shape: &ellipse, Label: &caption, Width: &width, Height: &size},
		{Op: "addText", Text: &caption, Width: &width, X: &x, Y: &y},
	})
	require.Equal(t, WhiteboardEditSuccess, first.Outcome)
	from, to, label, fixed := first.AddedElementIDs[0], first.AddedElementIDs[1], first.AddedElementIDs[2], first.AddedElementIDs[3]

	next, frame := "one two three", WhiteboardElementID("frame")
	addElement(doc, string(frame), map[string]any{"id": string(frame), "type": "frame", "index": "Zz"})
	elements := doc.GetMap("elements")
	child, ok := elements.Get(string(fixed)).(*ycrdt.YMap)
	require.True(t, ok)
	child.Set("frameId", string(frame))
	second := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{
		{Op: "setText", ElementID: &to, Text: &next},
		{Op: "setText", ElementID: &fixed, Text: &next},
		{Op: "connect", FromID: &from, ToID: &to},
		{Op: "remove", ElementID: &frame},
	})
	require.Equal(t, WhiteboardEditSuccess, second.Outcome)
	require.Len(t, second.AddedElementIDs, 1)
	require.Equal(t, width, number(child.Get("width")))
	require.Equal(t, ycrdt.NullType{}, child.Get("frameId"))

	arrow := second.AddedElementIDs[0]
	third := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{
		{Op: "remove", ElementID: &arrow},
		{Op: "remove", ElementID: &label},
	})
	require.Equal(t, WhiteboardEditSuccess, third.Outcome)
	for _, id := range []WhiteboardElementID{from, to} {
		element, ok := elements.Get(string(id)).(*ycrdt.YMap)
		require.True(t, ok)
		bound, ok := element.Get("boundElements").(*ycrdt.YMap)
		require.True(t, ok)
		require.Zero(t, bound.GetSize())
	}
}

func TestWhiteboardEditRejectsInvalidShapeTextAndReferences(t *testing.T) {
	shape, wrong, blank, caption := "rectangle", "triangle", "", "label"
	badSize := -1.0
	target := WhiteboardElementID("image")
	for _, operation := range []WhiteboardOperation{
		{Op: "addShape", Shape: &wrong},
		{Op: "addShape", Shape: &shape, Width: &badSize},
		{Op: "addText", Text: &blank},
		{Op: "setText", ElementID: &target, Text: &caption},
		{Op: "setText", ElementID: &target, Text: &blank},
		{Op: "connect", FromID: &target},
	} {
		t.Run(operation.Op, func(t *testing.T) {
			doc := ycrdt.NewDoc("mcp-invalid")
			defer doc.Destroy()
			addElement(doc, string(target), map[string]any{"id": string(target), "type": "image", "index": "a0"})
			result := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{operation})
			require.Equal(t, "invalid", result.Outcome)
			require.Empty(t, result.AddedElementIDs)
		})
	}
}

func TestWhiteboardEditWrapsAutomaticPlacementIntoAnotherRow(t *testing.T) {
	doc := ycrdt.NewDoc("mcp-row-wrap")
	defer doc.Destroy()
	shape := "rectangle"
	operations := make([]WhiteboardOperation, 6)
	for i := range operations {
		operations[i] = WhiteboardOperation{Op: "addShape", Shape: &shape}
	}
	result := stageWhiteboardEdit(t.Context(), doc, operations)
	require.Equal(t, WhiteboardEditSuccess, result.Outcome)
	require.Len(t, result.AddedElementIDs, len(operations))
	last, ok := doc.GetMap("elements").Get(string(result.AddedElementIDs[5])).(*ycrdt.YMap)
	require.True(t, ok)
	require.Zero(t, number(last.Get("x")))
	require.Equal(t, 140.0, number(last.Get("y")))
}

func TestWhiteboardEditCancellationDistinguishesPreparationAndApply(t *testing.T) {
	r := &Room{ctx: t.Context(), commands: make(chan command, 1), done: make(chan struct{})}
	r.lc.activate()
	r.commands <- command{kind: cmdMessage}
	expired, cancelExpired := context.WithCancel(t.Context())
	cancelExpired()
	_, outcome := r.whiteboardSnapshot(expired)
	require.Equal(t, "busy", outcome)
	require.Equal(t, cmdMessage, (<-r.commands).kind)

	for _, capture := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		caught := make(chan command, 1)
		go func() {
			select {
			case c := <-r.commands:
				caught <- c
				cancel()
			case <-ctx.Done():
			}
		}()
		if capture {
			_, result := r.whiteboardSnapshot(ctx)
			require.Equal(t, "cancelled-before-go", result)
			require.Equal(t, cmdWhiteboardSnapshot, (<-caught).kind)
		} else {
			result := r.submitWhiteboardEdit(ctx, uuid.New(), nil, WhiteboardEditResult{})
			require.Equal(t, WhiteboardEditIndeterminate, result.Outcome)
			require.Equal(t, cmdWhiteboardEdit, (<-caught).kind)
		}
	}
}

type failingWhiteboardMetadata struct {
	port.MetadataStore
}

func (failingWhiteboardMetadata) Load(context.Context, model.DocumentID) (model.Metadata, error) {
	return model.Metadata{}, errors.New("fixture metadata unavailable")
}

func TestWhiteboardEditReportsUnavailableWhenTheRoomCannotOpen(t *testing.T) {
	id := uuid.New()
	shape := "rectangle"
	edit := WhiteboardEdit{Actor: uuid.New(), Operations: []WhiteboardOperation{{Op: "addShape", Shape: &shape}}}
	deps := newTestDeps()
	deps.Metadata = failingWhiteboardMetadata{deps.Metadata}
	offline := NewManager(t.Context(), deps.Deps, DefaultRoomConfig(), nil, zap.NewNop())
	t.Cleanup(offline.Close)
	require.Equal(t, "unavailable", offline.EditWhiteboard(t.Context(), id, edit).Outcome)

	closed, _ := testManager(t, RoomConfig{})
	require.NoError(t, closed.PreRegister(t.Context(), model.Metadata{ID: model.DocumentID(id.String()), ContentType: model.ContentTypeWhiteboard}))
	closed.Close()
	require.Equal(t, "unavailable", closed.EditWhiteboard(t.Context(), id, edit).Outcome)
}

func TestWhiteboardEditRefusesMalformedSavedGeometryAndFonts(t *testing.T) {
	shape, text := "rectangle", "text"
	id := WhiteboardElementID("retained")
	for _, tc := range []struct {
		properties any
		operation  WhiteboardOperation
	}{
		{"not an element map", WhiteboardOperation{Op: "addShape", Shape: &shape}},
		{map[string]any{"width": "not a number", "type": "rectangle"}, WhiteboardOperation{Op: "addShape", Shape: &shape}},
		{map[string]any{"width": "not a number", "type": "rectangle"}, WhiteboardOperation{Op: "addText", Text: &text}},
		{map[string]any{"type": "text", "fontFamily": 99, "fontSize": 20, "lineHeight": 1.25}, WhiteboardOperation{Op: "setText", ElementID: &id, Text: &text}},
	} {
		doc := ycrdt.NewDoc("mcp-malformed-saved")
		if properties, ok := tc.properties.(map[string]any); ok {
			addElement(doc, string(id), properties)
		} else {
			doc.GetMap("elements").Set(string(id), tc.properties)
		}
		result := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{tc.operation})
		doc.Destroy()
		require.Equal(t, "invalid", result.Outcome)
		require.Empty(t, result.AddedElementIDs)
	}
}

func TestWhiteboardEditAddsBindingsToAnExistingShapeAndRemovesItsLabel(t *testing.T) {
	doc := ycrdt.NewDoc("mcp-existing-shape")
	defer doc.Destroy()
	old := WhiteboardElementID("existing")
	addElement(doc, string(old), map[string]any{"id": string(old), "type": "rectangle", "index": "az", "width": 200, "height": 100})
	shape, caption := "rectangle", "label"
	batch := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{{Op: "addShape", Shape: &shape, Label: &caption}})
	require.Equal(t, WhiteboardEditSuccess, batch.Outcome)
	target, label := batch.AddedElementIDs[0], batch.AddedElementIDs[1]
	result := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{
		{Op: "connect", FromID: &old, ToID: &target},
		{Op: "remove", ElementID: &target},
	})
	require.Equal(t, WhiteboardEditSuccess, result.Outcome)
	require.Len(t, result.AddedElementIDs, 1)
	elements := doc.GetMap("elements")
	deletedLabel, ok := elements.Get(string(label)).(*ycrdt.YMap)
	require.True(t, ok)
	require.Equal(t, true, deletedLabel.Get("isDeleted"))
	refused := stageWhiteboardEdit(t.Context(), doc, []WhiteboardOperation{{Op: "remove", ElementID: &label}})
	require.Equal(t, "invalid", refused.Outcome)
}

func TestWhiteboardEditDoesNotApplyACancelledCommand(t *testing.T) {
	room := &Room{ctx: t.Context(), commands: make(chan command, 1), done: make(chan struct{})}
	room.lc.activate()
	room.commands <- command{kind: cmdMessage}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reply := room.submitWhiteboardEdit(ctx, uuid.New(), nil, WhiteboardEditResult{})
	require.Equal(t, "busy", reply.Outcome)
	require.Equal(t, cmdMessage, (<-room.commands).kind)
	reply = room.editWhiteboard(&whiteboardEditCommand{requestErr: ctx.Err})
	require.Equal(t, "cancelled-before-go", reply.Outcome)
}
