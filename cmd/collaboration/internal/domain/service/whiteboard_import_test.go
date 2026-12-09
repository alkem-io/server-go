package service

import (
	"encoding/json"
	"maps"
	"testing"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/whiteboard"
)

func exportedImportElement(id, kind, index string) map[string]any {
	return map[string]any{
		"id": id, "type": kind, "index": index, "x": 1, "y": 2, "width": 20, "height": 10,
		"angle": 0, "strokeColor": "#000", "backgroundColor": "transparent", "fillStyle": "solid",
		"strokeWidth": 1, "strokeStyle": "solid", "roundness": nil, "roughness": 1, "opacity": 100,
		"seed": 2, "version": 1, "versionNonce": 1, "isDeleted": false, "groupIds": []string{},
		"frameId": nil, "boundElements": nil, "updated": 5, "link": nil, "locked": false,
	}
}

func TestWhiteboardImportPreservesLiveSceneAndReferences(t *testing.T) {
	main := ycrdt.NewDoc("import")
	t.Cleanup(main.Destroy)
	addElement(main, "existing", map[string]any{"index": "a0", "type": "rectangle", "groupIds": ycrdt.ArrayAny{"group"}})
	main.GetMap("files").Set("asset", uuid.NewString())
	main.GetMap("appState").Set("viewBackgroundColor", "#333")
	snapshot, err := ycrdt.EncodeStateAsUpdateV2(main, nil)
	require.NoError(t, err)
	scratch, err := decodeProjection(t.Context(), "board", snapshot)
	require.NoError(t, err)
	t.Cleanup(scratch.Destroy)

	frame := exportedImportElement("frame", "frame", "a0")
	frame["name"] = "Group frame"
	box := exportedImportElement("box", "rectangle", "a1")
	box["frameId"], box["groupIds"] = "frame", []string{"group"}
	box["boundElements"] = []map[string]string{{"id": "label", "type": "text"}, {"id": "link", "type": "arrow"}}
	text := exportedImportElement("label", "text", "a2")
	text["text"], text["originalText"], text["containerId"] = "label text", "label text", "box"
	text["fontSize"], text["fontFamily"], text["lineHeight"] = 20, 1, 1.25
	text["textAlign"], text["verticalAlign"], text["autoResize"] = "center", "middle", true
	image := exportedImportElement("image", "image", "a3")
	image["fileId"], image["status"], image["scale"], image["crop"] = "asset", "saved", []int{1, -1}, nil
	image["groupIds"] = []string{"group"}
	arrow := exportedImportElement("link", "arrow", "a4")
	arrow["points"], arrow["elbowed"] = [][2]int{{0, 0}, {0, 10}}, true
	arrow["startBinding"] = map[string]any{"elementId": "box", "fixedPoint": []float64{0.5, 0.5}, "mode": "inside"}
	arrow["endBinding"], arrow["startArrowhead"], arrow["endArrowhead"] = nil, nil, "arrow"
	dead := exportedImportElement("gone", "ellipse", "a5")
	dead["isDeleted"] = true
	file := uuid.New()
	input := whiteboard.SceneImport{TargetFileIDs: map[string]uuid.UUID{"asset": file}}
	for _, element := range []map[string]any{frame, box, text, image, arrow, dead} {
		raw, err := json.Marshal(element)
		require.NoError(t, err)
		input.Elements = append(input.Elements, raw)
	}
	addElement(main, "concurrent", map[string]any{"index": "a1", "type": "ellipse"})
	delta, result := prepareWhiteboardEdit(t.Context(), scratch, WhiteboardEdit{Import: &input})
	require.Equal(t, WhiteboardEditSuccess, result.Outcome)
	require.Len(t, result.AddedElementIDs, 5)
	require.Equal(t, []WhiteboardOperationResult{{Op: "importScene", ElementIDs: result.AddedElementIDs}}, result.Summary)
	require.NoError(t, ycrdt.ApplyUpdate(main, delta, nil))
	elements := main.GetMap("elements")
	require.NotNil(t, elements.Get("existing"))
	require.NotNil(t, elements.Get("concurrent"))
	require.Equal(t, "#333", main.GetMap("appState").Get("viewBackgroundColor"))
	require.Nil(t, elements.Get("gone"))
	for i, original := range []string{"frame", "box", "label", "image", "link"} {
		require.NotEqual(t, original, string(result.AddedElementIDs[i]))
	}
	imported := func(i int) *ycrdt.YMap { return elements.Get(string(result.AddedElementIDs[i])).(*ycrdt.YMap) }
	require.Equal(t, string(result.AddedElementIDs[0]), imported(1).Get("frameId"))
	require.Equal(t, string(result.AddedElementIDs[1]), imported(2).Get("containerId"))
	require.Equal(t, "text", imported(1).Get("boundElements").(*ycrdt.YMap).Get(string(result.AddedElementIDs[2])))
	require.Equal(t, "arrow", imported(1).Get("boundElements").(*ycrdt.YMap).Get(string(result.AddedElementIDs[4])))
	require.Equal(t, string(result.AddedElementIDs[1]), imported(4).Get("startBinding").(ycrdt.Object).GetOr("elementId"))
	require.Equal(t, imported(1).Get("groupIds"), imported(3).Get("groupIds"))
	require.NotEqual(t, ycrdt.ArrayAny{"group"}, imported(1).Get("groupIds"))
	asset := imported(3).Get("fileId").(string)
	require.NotEqual(t, "asset", asset)
	require.Equal(t, file.String(), main.GetMap("files").Get(asset))
	for i := 1; i < len(result.AddedElementIDs); i++ {
		require.Less(t, imported(i-1).Get("index").(string), imported(i).Get("index").(string))
	}
}

func TestWhiteboardImportRefusesInvalidExportBeforeDelta(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"unknown field":    func(e map[string]any) { e["unrecognised"] = 1 },
		"invalid order":    func(e map[string]any) { e["index"] = "a0b0" },
		"short order key":  func(e map[string]any) { e["index"] = "a" },
		"bad order head":   func(e map[string]any) { e["index"] = "00" },
		"invalid type":     func(e map[string]any) { e["type"] = "selection" },
		"invalid width":    func(e map[string]any) { e["width"] = -1 },
		"duplicate groups": func(e map[string]any) { e["groupIds"] = []string{"x", "x"} },
		"lost reference":   func(e map[string]any) { e["frameId"] = "missing" },
		"self frame":       func(e map[string]any) { e["frameId"] = e["id"] },
		"duplicate edge": func(e map[string]any) {
			edge := map[string]string{"id": "edge", "type": "arrow"}
			e["boundElements"] = []map[string]string{edge, edge}
		},
		"missing geometry": func(e map[string]any) { delete(e, "width") },
		"only tombstones":  func(e map[string]any) { e["isDeleted"] = true },
	} {
		t.Run(name, func(t *testing.T) {
			doc := ycrdt.NewDoc("import")
			t.Cleanup(doc.Destroy)
			value := exportedImportElement("source", "rectangle", "a0")
			change(value)
			raw, err := json.Marshal(value)
			require.NoError(t, err)
			delta, result := prepareWhiteboardEdit(t.Context(), doc, WhiteboardEdit{
				Import: &whiteboard.SceneImport{Elements: []json.RawMessage{raw}, TargetFileIDs: map[string]uuid.UUID{}},
			})
			require.Equal(t, "invalid", result.Outcome)
			require.Empty(t, delta)
			require.Empty(t, doc.GetMap("elements").Keys())
		})
	}
}

func TestWhiteboardImportValidatesAssetsAndGeometry(t *testing.T) {
	arrow := exportedImportElement("arrow", "arrow", "Zz")
	arrow["points"], arrow["elbowed"] = [][2]int{{0, 0}, {0, 10}}, true
	arrow["startBinding"], arrow["endBinding"], arrow["startArrowhead"], arrow["endArrowhead"] = nil, nil, nil, "arrow"
	image := exportedImportElement("image", "image", "a1")
	image["fileId"], image["status"], image["scale"], image["crop"] = "file", "saved", []int{1, 1}, nil
	for _, scenario := range []struct {
		name    string
		element map[string]any
		change  func(map[string]any)
	}{
		{"missing admitted asset", image, func(map[string]any) {}},
		{"diagonal elbow", arrow, func(e map[string]any) { e["points"] = [][2]int{{0, 0}, {5, 5}} }},
		{"bad fixed segment", arrow, func(e map[string]any) {
			e["fixedSegments"] = []map[string]any{{"index": 2, "start": [2]int{0, 0}, "end": [2]int{0, 1}}}
		}},
		{"arrow endpoint absent", arrow, func(e map[string]any) {
			e["startBinding"] = map[string]any{"elementId": "missing", "fixedPoint": []int{0, 1}, "mode": "inside"}
		}},
		{"dangling bound arrow", exportedImportElement("box", "rectangle", "a0"), func(e map[string]any) {
			e["boundElements"] = []map[string]string{{"id": "missing", "type": "arrow"}}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			doc := ycrdt.NewDoc("import")
			t.Cleanup(doc.Destroy)
			value := maps.Clone(scenario.element)
			scenario.change(value)
			raw, err := json.Marshal(value)
			require.NoError(t, err)
			result := stageWhiteboardImport(doc, whiteboard.SceneImport{Elements: []json.RawMessage{raw}, TargetFileIDs: map[string]uuid.UUID{}})
			require.Equal(t, "invalid", result.Outcome)
			require.Empty(t, doc.GetMap("elements").Keys())
		})
	}
}

func TestWhiteboardImportRefusesMalformedLiveDestination(t *testing.T) {
	valid, err := json.Marshal(exportedImportElement("source", "ellipse", "a0"))
	require.NoError(t, err)
	input := whiteboard.SceneImport{Elements: []json.RawMessage{valid}, TargetFileIDs: map[string]uuid.UUID{}}
	for _, change := range []struct {
		name string
		set  func(*ycrdt.Doc)
	}{
		{"non-element entry", func(doc *ycrdt.Doc) { doc.GetMap("elements").Set("older", "not an element") }},
		{"missing fractional order", func(doc *ycrdt.Doc) {
			addElement(doc, "older", map[string]any{"type": "text"})
		}},
		{"embedded bytes as existing locator", func(doc *ycrdt.Doc) {
			doc.GetMap("files").Set("older", "data:image/png;base64,AAAA")
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			doc := ycrdt.NewDoc("import")
			t.Cleanup(doc.Destroy)
			change.set(doc)
			before := append([]string(nil), doc.GetMap("elements").Keys()...)
			require.Equal(t, "invalid", stageWhiteboardImport(doc, input).Outcome)
			require.Equal(t, before, append([]string(nil), doc.GetMap("elements").Keys()...))
		})
	}
}
