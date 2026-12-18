package service

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"unicode"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
	"github.com/alkem-io/server-go/internal/domain/whiteboard"
)

// WhiteboardElementID is an Excalidraw scene key. Stored scenes may use arbitrary strings.
type WhiteboardElementID string

type WhiteboardOperation struct {
	Op          string               `json:"op"`
	Shape       *string              `json:"shape,omitempty"`
	Label       *string              `json:"label,omitempty"`
	FillColor   *string              `json:"fillColor,omitempty"`
	StrokeColor *string              `json:"strokeColor,omitempty"`
	X           *float64             `json:"x,omitempty"`
	Y           *float64             `json:"y,omitempty"`
	Width       *float64             `json:"width,omitempty"`
	Height      *float64             `json:"height,omitempty"`
	FontSize    *float64             `json:"fontSize,omitempty"`
	Text        *string              `json:"text,omitempty"`
	FromID      *WhiteboardElementID `json:"fromId,omitempty"`
	ToID        *WhiteboardElementID `json:"toId,omitempty"`
	ArrowLabel  *string              `json:"arrowLabel,omitempty"`
	ElementID   *WhiteboardElementID `json:"elementId,omitempty"`
}

type WhiteboardEdit struct {
	Actor      uuid.UUID               `json:"actor"`
	Operations []WhiteboardOperation   `json:"operations,omitempty"`
	Import     *whiteboard.SceneImport `json:"import,omitempty"`
}

type WhiteboardOperationResult struct {
	Op         string                `json:"op"`
	ElementIDs []WhiteboardElementID `json:"elementIds"`
}

type WhiteboardEditResult struct {
	Outcome         string                      `json:"outcome"`
	AddedElementIDs []WhiteboardElementID       `json:"addedElementIds,omitempty"`
	Summary         []WhiteboardOperationResult `json:"summary,omitempty"`
}

const (
	WhiteboardEditSuccess       = "durable-success"
	WhiteboardEditIndeterminate = "indeterminate-after-go"
)

type whiteboardEditCommand struct {
	requestErr func() error
	actor      uuid.UUID
	delta      []byte
	result     WhiteboardEditResult
	done       chan WhiteboardEditResult
}

func (m *Manager) whiteboardDocument(ctx context.Context, document model.DocumentID) (*ycrdt.Doc, uint64, string) {
	epoch, meta, err := m.openDocument(ctx, document)
	if errors.Is(err, ErrDocumentUnknown) || errors.Is(err, ErrForbidden) || err == nil && meta.ContentType != model.ContentTypeWhiteboard {
		return nil, 0, "forbidden"
	}
	if err != nil {
		return nil, 0, "unavailable"
	}
	room, err := m.acquire(ctx, document, meta.ContentType, epoch)
	if err != nil {
		return nil, 0, "unavailable"
	}
	snapshot, outcome := room.whiteboardSnapshot(ctx)
	if outcome != "" {
		return nil, 0, outcome
	}
	doc, err := decodeProjection(ctx, document, snapshot)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, whiteboardContextOutcome(ctx.Err())
		}
		return nil, 0, "unavailable"
	}
	return doc, epoch, ""
}

func (m *Manager) EditWhiteboard(ctx context.Context, id uuid.UUID, edit WhiteboardEdit) WhiteboardEditResult {
	document := model.DocumentID(id.String())
	doc, epoch, outcome := m.whiteboardDocument(ctx, document)
	if outcome != "" {
		return WhiteboardEditResult{Outcome: outcome}
	}
	defer doc.Destroy()
	delta, result := prepareWhiteboardEdit(ctx, doc, edit)
	if result.Outcome != WhiteboardEditSuccess {
		return result
	}
	// An empty room can idle out during preparation. Acquire the current room
	// at the same delete epoch before merging the prepared Yjs delta.
	room, err := m.acquire(ctx, document, model.ContentTypeWhiteboard, epoch)
	if err != nil {
		return WhiteboardEditResult{Outcome: "unavailable"}
	}
	return room.submitWhiteboardEdit(ctx, edit.Actor, delta, result)
}

type WhiteboardScene struct {
	Elements []ycrdt.Object `json:"elements"`
	Files    ycrdt.Object   `json:"files"`
}

func (m *Manager) ReadWhiteboardScene(ctx context.Context, id uuid.UUID) (WhiteboardScene, string) {
	doc, _, outcome := m.whiteboardDocument(ctx, model.DocumentID(id.String()))
	if outcome != "" {
		return WhiteboardScene{}, outcome
	}
	defer doc.Destroy()
	rows := doc.GetMap("elements")
	ids := slices.Sorted(slices.Values(rows.Keys()))
	elements := make([]ycrdt.Object, 0, len(ids))
	for _, id := range ids {
		element, ok := rows.Get(id).(*ycrdt.YMap)
		if !ok {
			return WhiteboardScene{}, "unavailable"
		}
		value := element.ToJSON().(ycrdt.Object)
		if deleted, _ := value.GetOr("isDeleted").(bool); deleted {
			continue
		}
		value.Set("id", id)
		if bindings, ok := element.Get("boundElements").(*ycrdt.YMap); ok {
			var attached []map[string]any
			textAttached := false
			for _, key := range slices.Sorted(slices.Values(bindings.Keys())) {
				kind := bindings.Get(key)
				if kind == "text" && textAttached {
					continue
				}
				textAttached = textAttached || kind == "text"
				attached = append(attached, map[string]any{"id": key, "type": kind})
			}
			value.Set("boundElements", attached)
		}
		elements = append(elements, value)
	}
	slices.SortStableFunc(elements, func(a, b ycrdt.Object) int {
		left, _ := a.GetOrNull("index").(string)
		right, _ := b.GetOrNull("index").(string)
		return cmp.Compare(left, right)
	})
	return WhiteboardScene{Elements: elements, Files: doc.GetMap("files").ToJSON().(ycrdt.Object)}, ""
}

func (r *Room) whiteboardSnapshot(ctx context.Context) ([]byte, string) {
	snapshot := make(chan []byte, 1)
	if !r.enqueueCtx(ctx, command{kind: cmdWhiteboardSnapshot, whiteboardSnapshot: snapshot}) {
		return nil, "busy"
	}
	select {
	case state := <-snapshot:
		if state != nil {
			return state, ""
		}
	case <-ctx.Done():
		return nil, whiteboardContextOutcome(ctx.Err())
	case <-r.done:
	}
	return nil, "unavailable"
}

func prepareWhiteboardEdit(ctx context.Context, doc *ycrdt.Doc, edit WhiteboardEdit) ([]byte, WhiteboardEditResult) {
	vector := ycrdt.EncodeStateVector(doc)
	var result WhiteboardEditResult
	if edit.Import == nil {
		result = stageWhiteboardEdit(ctx, doc, edit.Operations)
	} else {
		result = stageWhiteboardImport(doc, *edit.Import)
	}
	if result.Outcome != WhiteboardEditSuccess {
		return nil, result
	}
	delta, err := ycrdt.EncodeStateAsUpdate(doc, vector)
	if err != nil {
		return nil, WhiteboardEditResult{Outcome: "unavailable"}
	}
	if err := ctx.Err(); err != nil {
		return nil, WhiteboardEditResult{Outcome: whiteboardContextOutcome(err)}
	}
	return delta, result
}

func whiteboardContextOutcome(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout-before-go"
	}
	return "cancelled-before-go"
}

func (r *Room) submitWhiteboardEdit(ctx context.Context, actor uuid.UUID, delta []byte, result WhiteboardEditResult) WhiteboardEditResult {
	done := make(chan WhiteboardEditResult, 1)
	c := command{kind: cmdWhiteboardEdit, whiteboardEdit: &whiteboardEditCommand{requestErr: ctx.Err, actor: actor, delta: delta, result: result, done: done}}
	if !r.enqueueCtx(ctx, c) {
		return WhiteboardEditResult{Outcome: "busy"}
	}
	select {
	case result := <-done:
		return result
	case <-r.done:
	case <-ctx.Done():
	}
	return WhiteboardEditResult{Outcome: WhiteboardEditIndeterminate}
}

func (r *Room) handleWhiteboardSnapshot(result chan []byte, armIdle func()) {
	state, err := ycrdt.EncodeStateAsUpdateV2(r.doc, nil)
	if err != nil {
		r.logger.Error("capture whiteboard edit state", zap.Error(err))
	}
	result <- state
	if len(r.members) == 0 {
		armIdle()
	}
}

func (r *Room) handleWhiteboardEdit(edit *whiteboardEditCommand, armSave, armIdle func()) bool {
	edit.done <- r.editWhiteboard(edit)
	if !r.lc.is(stateActive) {
		return false
	}
	if r.dirty {
		armSave()
	}
	if len(r.members) == 0 {
		armIdle()
	}
	return true
}

func (r *Room) editWhiteboard(edit *whiteboardEditCommand) WhiteboardEditResult {
	if err := edit.requestErr(); err != nil {
		return WhiteboardEditResult{Outcome: whiteboardContextOutcome(err)}
	}
	if r.applyUpdate(edit.delta, updateOrigin{actor: edit.actor}) != applyOK {
		return WhiteboardEditResult{Outcome: "resource-exhausted-before-go"}
	}
	if r.contributionEnabled() {
		r.contributors[edit.actor] = struct{}{}
	}
	r.persistNow()
	if r.dirty {
		return WhiteboardEditResult{Outcome: WhiteboardEditIndeterminate}
	}
	return edit.result
}

type sceneEdit struct {
	elements *ycrdt.YMap
	index    string
	row      map[string]bool
	measure  map[int]func(string, float64) float64
	bounds   map[*ycrdt.YMap][4]float64
}

func stageWhiteboardEdit(ctx context.Context, doc *ycrdt.Doc, operations []WhiteboardOperation) WhiteboardEditResult {
	edit := sceneEdit{elements: doc.GetMap("elements"), row: make(map[string]bool), measure: make(map[int]func(string, float64) float64), bounds: make(map[*ycrdt.YMap][4]float64)}
	for _, value := range edit.elements.Entries() {
		element, ok := value.(*ycrdt.YMap)
		if !ok {
			return WhiteboardEditResult{Outcome: "invalid"}
		}
		index, _ := element.Get("index").(string)
		edit.index = max(edit.index, index)
	}
	result := WhiteboardEditResult{Outcome: WhiteboardEditSuccess}
	doc.Transact(func(*ycrdt.Transaction) {
		for _, op := range operations {
			if err := ctx.Err(); err != nil {
				result = WhiteboardEditResult{Outcome: whiteboardContextOutcome(err)}
				return
			}
			ids := edit.apply(op)
			if len(ids) == 0 {
				result = WhiteboardEditResult{Outcome: "invalid"}
				return
			}
			result.Summary = append(result.Summary, WhiteboardOperationResult{Op: op.Op, ElementIDs: ids[:1]})
			if op.Op != "remove" {
				start := 0
				if op.Op == "setText" {
					start = 1
				}
				result.AddedElementIDs = append(result.AddedElementIDs, ids[start:]...)
			}
		}
	}, nil)
	return result
}

func (s *sceneEdit) apply(op WhiteboardOperation) []WhiteboardElementID {
	switch op.Op {
	case "addShape":
		return s.addShape(op)
	case "addText":
		return s.addText(op)
	case "connect":
		return s.connect(op)
	case "setText", "remove":
		return s.change(op)
	default:
		return nil
	}
}

func (s *sceneEdit) addShape(op WhiteboardOperation) []WhiteboardElementID {
	shape := valueOr(op.Shape, "")
	switch shape {
	case "rectangle", "ellipse", "diamond":
	default:
		return nil
	}
	width, height := valueOr(op.Width, 200.0), valueOr(op.Height, 100.0)
	if width <= 0 || height <= 0 {
		return nil
	}
	x, y, ok := s.position(op, width)
	if !ok {
		return nil
	}
	id, element := s.add(shape, x, y, width, height, op.StrokeColor)
	element.Set("backgroundColor", valueOr(op.FillColor, "transparent"))
	s.markRow(op, id)
	if label := strings.TrimSpace(valueOr(op.Label, "")); label != "" {
		return s.addLabel(id, element, *op.Label)
	}
	return []WhiteboardElementID{id}
}

func (s *sceneEdit) addText(op WhiteboardOperation) []WhiteboardElementID {
	size := valueOr(op.FontSize, 20.0)
	if strings.TrimSpace(valueOr(op.Text, "")) == "" || size <= 0 || valueOr(op.Width, 1.0) <= 0 {
		return nil
	}
	measure := s.textMeasurer(5)
	if measure == nil {
		return nil
	}
	original := normalizeBoardText(*op.Text)
	limit := 0.0
	if op.Width != nil {
		limit = max(*op.Width, measure(" ", size)+10)
	}
	text, width, height := textLayout(original, size, 1.25, limit, measure)
	if limit > 0 {
		width = limit
	}
	x, y, ok := s.position(op, width)
	if !ok {
		return nil
	}
	id, el := s.add("text", x, y, width, height, op.StrokeColor)
	setSceneText(el, original, text, size, op.Width == nil)
	el.Set("containerId", ycrdt.NullType{})
	s.markRow(op, id)
	return []WhiteboardElementID{id}
}

func (s *sceneEdit) connect(op WhiteboardOperation) []WhiteboardElementID {
	fromID, toID := valueOr(op.FromID, WhiteboardElementID("")), valueOr(op.ToID, WhiteboardElementID(""))
	from, to := s.live(fromID), s.live(toID)
	if !arrowTarget(from) || !arrowTarget(to) {
		return nil
	}
	x1, y1 := center(from)
	x2, y2 := center(to)
	dx, dy := x2-x1, y2-y1
	id, arrow := s.add("arrow", x1, y1, math.Abs(dx), math.Abs(dy), nil)
	arrow.Set("points", ycrdt.ArrayAny{ycrdt.ArrayAny{0., 0.}, ycrdt.ArrayAny{dx, dy}})
	arrow.Set("startBinding", binding(fromID))
	arrow.Set("endBinding", binding(toID))
	arrow.Set("startArrowhead", ycrdt.NullType{})
	arrow.Set("endArrowhead", "arrow")
	arrow.Set("elbowed", false)
	appendBinding(from, id, "arrow")
	appendBinding(to, id, "arrow")
	if strings.TrimSpace(valueOr(op.ArrowLabel, "")) == "" {
		return []WhiteboardElementID{id}
	}
	return s.addLabel(id, arrow, *op.ArrowLabel)
}

func (s *sceneEdit) change(op WhiteboardOperation) []WhiteboardElementID {
	id := valueOr(op.ElementID, WhiteboardElementID(""))
	el := s.live(id)
	if el == nil {
		return nil
	}
	if op.Op == "remove" {
		s.remove(id, el)
		return []WhiteboardElementID{id}
	}
	text := valueOr(op.Text, "")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	label := el
	switch el.Get("type") {
	case "text":
	case "rectangle", "ellipse", "diamond", "arrow":
		label = s.boundText(el)
		if label == nil {
			return s.addLabel(id, el, text)
		}
	default:
		return nil
	}
	if !s.resizeText(label, text) {
		return nil
	}
	return []WhiteboardElementID{id}
}

func (s *sceneEdit) remove(id WhiteboardElementID, el *ycrdt.YMap) {
	el.Set("isDeleted", true)
	switch el.Get("type") {
	case "arrow":
		for _, end := range []string{"startBinding", "endBinding"} {
			bound, _ := el.Get(end).(ycrdt.Object)
			owner, _ := bound.GetOr("elementId").(string)
			s.detach(WhiteboardElementID(owner), id)
		}
	case "text":
		owner, _ := el.Get("containerId").(string)
		s.detach(WhiteboardElementID(owner), id)
	case "frame", "magicframe":
		for _, value := range s.elements.Entries() {
			if child, ok := value.(*ycrdt.YMap); ok && child.Get("frameId") == string(id) {
				child.Set("frameId", ycrdt.NullType{})
			}
		}
	}
	if bound, _ := el.Get("boundElements").(*ycrdt.YMap); bound != nil {
		for relatedID, kind := range bound.Entries() {
			related := s.live(WhiteboardElementID(relatedID))
			if related == nil {
				continue
			}
			if kind == "text" {
				related.Set("isDeleted", true)
			} else {
				disconnect(related, id)
			}
			bound.Delete(relatedID)
		}
	}
}

func disconnect(arrow *ycrdt.YMap, id WhiteboardElementID) {
	for _, end := range []string{"startBinding", "endBinding"} {
		bound, _ := arrow.Get(end).(ycrdt.Object)
		if bound.GetOr("elementId") == string(id) {
			arrow.Set(end, ycrdt.NullType{})
		}
	}
}

func (s *sceneEdit) detach(owner, id WhiteboardElementID) {
	if element := s.live(owner); element != nil {
		if bound, _ := element.Get("boundElements").(*ycrdt.YMap); bound != nil {
			bound.Delete(string(id))
		}
	}
}

func (s *sceneEdit) live(id WhiteboardElementID) *ycrdt.YMap {
	el, _ := s.elements.Get(string(id)).(*ycrdt.YMap)
	if el == nil {
		return nil
	}
	if deleted, _ := el.Get("isDeleted").(bool); deleted {
		return nil
	}
	return el
}

func (s *sceneEdit) boundText(el *ycrdt.YMap) *ycrdt.YMap {
	bound, _ := el.Get("boundElements").(*ycrdt.YMap)
	var first string
	if bound != nil {
		for id, kind := range bound.Entries() {
			if kind == "text" && (first == "" || id < first) {
				first = id
			}
		}
	}
	return s.live(WhiteboardElementID(first))
}

func (s *sceneEdit) addLabel(ownerID WhiteboardElementID, owner *ycrdt.YMap, text string) []WhiteboardElementID {
	stroke, _ := owner.Get("strokeColor").(string)
	label, el := s.add("text", 0, 0, 0, 0, &stroke)
	setSceneText(el, text, text, 20, true)
	el.Set("containerId", string(ownerID))
	el.Set("textAlign", "center")
	el.Set("verticalAlign", "middle")
	if !s.resizeText(el, text) {
		return nil
	}
	appendBinding(owner, label, "text")
	return []WhiteboardElementID{ownerID, label}
}

func (s *sceneEdit) resizeText(label *ycrdt.YMap, text string) bool {
	size := number(label.Get("fontSize"))
	lineHeight := number(label.Get("lineHeight"))
	family := int(number(label.Get("fontFamily")))
	measure := s.textMeasurer(family)
	if measure == nil || size <= 0 || lineHeight <= 0 {
		return false
	}
	text = normalizeBoardText(text)
	container, _ := label.Get("containerId").(string)
	owner := s.live(WhiteboardElementID(container))
	autoResize, knownResizeMode := label.Get("autoResize").(bool)
	fixedWidth := knownResizeMode && !autoResize && owner == nil
	maxWidth := 0.0
	if fixedWidth {
		maxWidth = number(label.Get("width"))
	}
	if owner != nil {
		maxWidth = labelWidth(owner, size)
	}
	wrapped, width, height := textLayout(text, size, lineHeight, maxWidth, measure)
	if fixedWidth {
		width = maxWidth
	}
	label.Set("text", wrapped)
	label.Set("originalText", text)
	label.Set("width", width)
	label.Set("height", height)
	delete(s.bounds, label)
	if owner != nil {
		delete(s.bounds, owner)
		placeLabel(owner, label, width, height)
	}
	return true
}

func labelWidth(owner *ycrdt.YMap, size float64) float64 {
	width := number(owner.Get("width"))
	switch owner.Get("type") {
	case "arrow":
		return max(.7*width, 11*size)
	case "ellipse":
		width = math.Round(width / math.Sqrt2)
	case "diamond":
		width = math.Round(width / 2)
	}
	return width - 10
}

func placeLabel(owner, label *ycrdt.YMap, width, height float64) {
	x, y := center(owner)
	if owner.Get("type") == "arrow" {
		if points, ok := owner.Get("points").(ycrdt.ArrayAny); ok && len(points) == 2 {
			if end, ok := points[1].(ycrdt.ArrayAny); ok && len(end) == 2 {
				x = number(owner.Get("x")) + number(end[0])/2
				y = number(owner.Get("y")) + number(end[1])/2
			}
		}
	} else {
		// Inscribed text area and resulting height match the editor's shape padding.
		shapeHeight := math.Ceil(height) + 10
		switch owner.Get("type") {
		case "ellipse":
			shapeHeight = math.Round(shapeHeight * math.Sqrt2)
		case "diamond":
			shapeHeight *= 2
		}
		if shapeHeight > number(owner.Get("height")) {
			owner.Set("height", shapeHeight)
			x, y = center(owner)
		}
		label.Set("angle", number(owner.Get("angle")))
	}
	label.Set("x", x-width/2)
	label.Set("y", y-height/2)
}

func (s *sceneEdit) textMeasurer(family int) func(string, float64) float64 {
	if measure := s.measure[family]; measure != nil {
		return measure
	}
	measure, err := whiteboardrender.TextMeasurer(family)
	if err != nil {
		return nil
	}
	s.measure[family] = measure
	return measure
}

type sceneBounds struct {
	left, top, right, bottom float64
	empty                    bool
}

func (b *sceneBounds) include(bounds [4]float64) {
	left, top, right, bottom := bounds[0], bounds[1], bounds[2], bounds[3]
	if b.empty {
		*b = sceneBounds{left, top, right, bottom, false}
		return
	}
	b.left, b.top = min(b.left, left), min(b.top, top)
	b.right, b.bottom = max(b.right, right), max(b.bottom, bottom)
}

func (s *sceneEdit) position(op WhiteboardOperation, width float64) (float64, float64, bool) {
	if op.X != nil && op.Y != nil {
		return *op.X, *op.Y, true
	}
	all, row, other := sceneBounds{empty: true}, sceneBounds{empty: true}, sceneBounds{empty: true}
	for _, value := range s.elements.Entries() {
		el, _ := value.(*ycrdt.YMap)
		if el == nil {
			continue
		}
		if deleted, _ := el.Get("isDeleted").(bool); deleted {
			continue
		}
		bounds, known := s.bounds[el]
		if !known {
			var err error
			bounds, err = whiteboardrender.ElementBounds(el)
			if err != nil {
				return 0, 0, false
			}
			s.bounds[el] = bounds
		}
		id, _ := el.Get("id").(string)
		owner, _ := el.Get("containerId").(string)
		all.include(bounds)
		if s.row[id] || s.row[owner] {
			row.include(bounds)
		} else {
			other.include(bounds)
		}
	}
	switch {
	case all.empty:
		return 0, 0, true
	case row.empty:
		return all.left, all.bottom + 100, true
	case row.right-row.left+40+width <= 1200 && (other.empty || other.bottom <= row.top):
		return row.right + 40, row.top, true
	default:
		clear(s.row)
		return row.left, all.bottom + 40, true
	}
}

func (s *sceneEdit) markRow(op WhiteboardOperation, id WhiteboardElementID) {
	if op.X == nil || op.Y == nil {
		s.row[string(id)] = true
	}
}

func (s *sceneEdit) add(kind string, x, y, width, height float64, stroke *string) (WhiteboardElementID, *ycrdt.YMap) {
	key := uuid.New()
	id := key.String()
	s.index = nextSceneIndex(s.index)
	nonce := int(key.ID() >> 1)
	element := ycrdt.NewYMap(map[string]any{
		"id": id, "type": kind, "index": s.index, "x": x, "y": y, "width": width, "height": height,
		"angle": 0, "strokeColor": valueOr(stroke, "#1e1e1e"), "backgroundColor": "transparent",
		"fillStyle": "solid", "strokeWidth": 2, "strokeStyle": "solid", "roughness": 1, "opacity": 100,
		"seed": nonce, "isDeleted": false,
		"groupIds": ycrdt.ArrayAny{}, "boundElements": ycrdt.NewYMap(nil), "frameId": ycrdt.NullType{}, "link": ycrdt.NullType{},
		"locked": false, "roundness": ycrdt.NullType{},
	})
	s.elements.Set(id, element)
	return WhiteboardElementID(id), element
}

func nextSceneIndex(last string) string {
	const digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	if last == "" {
		return "a0"
	}
	i := strings.IndexByte(digits, last[len(last)-1])
	if i >= 0 && i < len(digits)-1 {
		return last[:len(last)-1] + string(digits[i+1])
	}
	return last + "V"
}

func center(el *ycrdt.YMap) (float64, float64) {
	return number(el.Get("x")) + number(el.Get("width"))/2, number(el.Get("y")) + number(el.Get("height"))/2
}

func arrowTarget(element *ycrdt.YMap) bool {
	if element == nil {
		return false
	}
	switch element.Get("type") {
	case "rectangle", "ellipse", "diamond", "image", "iframe", "embeddable", "frame", "magicframe":
		return true
	case "text":
		container, _ := element.Get("containerId").(string)
		return container == ""
	default:
		return false
	}
}

func binding(id WhiteboardElementID) ycrdt.Object {
	// Excalidraw uses the centre of each target as a centre-to-centre arrow's focus.
	return ycrdt.MakeObject("elementId", string(id), "mode", "orbit", "fixedPoint", ycrdt.ArrayAny{.5001, .5001})
}

func appendBinding(el *ycrdt.YMap, id WhiteboardElementID, kind string) {
	bound, _ := el.Get("boundElements").(*ycrdt.YMap)
	if bound == nil {
		bound = ycrdt.NewYMap(nil)
		el.Set("boundElements", bound)
	}
	bound.Set(string(id), kind)
}

var boardTextNormalizer = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "        ")

func normalizeBoardText(text string) string { return boardTextNormalizer.Replace(text) }

func textLayout(text string, size, lineHeight, limit float64, measure func(string, float64) float64) (string, float64, float64) {
	lines := strings.Split(text, "\n")
	var width float64
	wrapped := make([]string, 0, len(lines))
	for _, line := range lines {
		if limit <= 0 {
			wrapped = append(wrapped, line)
			continue
		}
		wording := []rune(line)
		for len(wording) != 0 {
			end := fittingTextPrefix(wording, size, limit, measure)
			if end == len(wording) {
				break
			}
			if !unicode.IsSpace(wording[end]) {
				for previous := end - 1; previous > 0; previous-- {
					if unicode.IsSpace(wording[previous]) {
						end = previous
						break
					}
				}
			}
			wrapped = append(wrapped, strings.TrimRightFunc(string(wording[:end]), unicode.IsSpace))
			wording = wording[end:]
			for len(wording) > 0 && unicode.IsSpace(wording[0]) {
				wording = wording[1:]
			}
		}
		if len(wording) > 0 || line == "" {
			wrapped = append(wrapped, string(wording))
		}
	}
	for _, line := range wrapped {
		if line == "" {
			line = " "
		}
		width = max(width, measure(line, size))
	}
	return strings.Join(wrapped, "\n"), width, float64(len(wrapped)) * size * lineHeight
}

func fittingTextPrefix(line []rune, size, limit float64, measure func(string, float64) float64) int {
	lo, hi := 1, min(2, len(line))
	for measure(string(line[:hi]), size) <= limit {
		if hi == len(line) {
			return hi
		}
		lo, hi = hi, min(2*hi, len(line))
	}
	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		if measure(string(line[:mid]), size) <= limit {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

func setSceneText(el *ycrdt.YMap, original, text string, size float64, autoResize bool) {
	el.Set("text", text)
	el.Set("originalText", original)
	el.Set("fontSize", size)
	el.Set("fontFamily", 5)
	el.Set("textAlign", "left")
	el.Set("verticalAlign", "top")
	el.Set("lineHeight", 1.25)
	el.Set("autoResize", autoResize)
}

func number(value any) float64 {
	switch n := value.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float32:
		return float64(n)
	case float64:
		return n
	default:
		return 0
	}
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}
