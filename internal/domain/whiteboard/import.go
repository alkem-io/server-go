package whiteboard

import (
	"encoding/json"
	"math"
	"slices"
	"strings"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

var importElementSchema = func() *jsonschema.Schema {
	const location = "mem://whiteboard-import/element"
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(importElementJSONSchema))
	if err != nil {
		panic(err)
	}
	if err := compiler.AddResource(location, doc); err != nil {
		panic(err)
	}
	return compiler.MustCompile(location)
}()

// Current Excalidraw v2 element fields from @excalidraw-yjs/element 0.5.6's sceneImport.
const importElementJSONSchema = `{
  "type":"object", "unevaluatedProperties":false,
  "required":["id","type","x","y","width","height","angle","strokeColor","backgroundColor","fillStyle","strokeWidth","strokeStyle","roundness","roughness","opacity","seed","version","versionNonce","index","isDeleted","groupIds","frameId","boundElements","updated","link","locked"],
  "properties":{
    "id":{"$ref":"#/$defs/id"}, "type":{"type":"string"}, "index":{"type":"string"},
    "x":{"type":"number"}, "y":{"type":"number"}, "angle":{"type":"number"},
    "width":{"$ref":"#/$defs/nonnegative"}, "height":{"$ref":"#/$defs/nonnegative"},
    "strokeColor":{"type":"string"}, "backgroundColor":{"type":"string"},
    "fillStyle":{"enum":["hachure","cross-hatch","solid","zigzag"]}, "strokeStyle":{"enum":["solid","dashed","dotted"]},
    "strokeWidth":{"$ref":"#/$defs/nonnegative"}, "roughness":{"$ref":"#/$defs/nonnegative"},
    "roundness":{"type":["null","object"],"required":["type"],"additionalProperties":false,"properties":{"type":{"enum":[1,2,3]},"value":{"type":"number"}}},
    "opacity":{"type":"number","minimum":0,"maximum":100}, "version":{"type":"number","minimum":1},
    "seed":{"type":"number"}, "versionNonce":{"type":"number"}, "updated":{"type":"number"},
    "isDeleted":{"type":"boolean"}, "locked":{"type":"boolean"}, "link":{"type":["null","string"]}, "customData":true,
    "groupIds":{"type":"array","uniqueItems":true,"items":{"$ref":"#/$defs/id"}}, "frameId":{"$ref":"#/$defs/nullableID"},
    "boundElements":{"type":["null","array"],"items":{"type":"object","required":["id","type"],"additionalProperties":false,"properties":{"id":{"type":"string"},"type":{"enum":["text","arrow"]}}}}
  },
  "oneOf":[
    {"properties":{"type":{"enum":["rectangle","ellipse","diamond","embeddable"]}}},
    {"properties":{"type":{"const":"iframe"},"customData":{"properties":{"generationData":{"$ref":"#/$defs/generation"}}}}},
    {"required":["name"],"properties":{"type":{"enum":["frame","magicframe"]},"name":{"type":["null","string"]}}},
    {"required":["fontSize","fontFamily","text","textAlign","verticalAlign","containerId","originalText","autoResize","lineHeight"],"properties":{
      "type":{"const":"text"},"text":{"type":"string"},"originalText":{"type":"string"},"autoResize":{"type":"boolean"},"containerId":{"$ref":"#/$defs/nullableID"},
      "fontSize":{"$ref":"#/$defs/positive"},"lineHeight":{"$ref":"#/$defs/positive"},"fontFamily":{"enum":[1,2,3,5,6,7,8,9,10]},
      "textAlign":{"enum":["left","center","right"]},"verticalAlign":{"enum":["top","middle","bottom"]}}},
    {"required":["fileId","status","scale","crop"],"properties":{"type":{"const":"image"},"fileId":{"$ref":"#/$defs/nullableID"},"status":{"enum":["pending","saved","error"]},
      "scale":{"type":"array","minItems":2,"maxItems":2,"items":{"enum":[-1,1]}},"crop":{"$ref":"#/$defs/crop"}}},
    {"allOf":[{"$ref":"#/$defs/linear"}],"required":["polygon"],"properties":{"type":{"const":"line"},"polygon":{"type":"boolean"}}},
    {"allOf":[{"$ref":"#/$defs/linear"}],"required":["elbowed"],"properties":{"type":{"const":"arrow"},"elbowed":{"type":"boolean"},
      "startIsSpecial":{"type":["null","boolean"]},"endIsSpecial":{"type":["null","boolean"]},"fixedSegments":{"type":["null","array"],"items":{"$ref":"#/$defs/segment"}}}},
    {"allOf":[{"$ref":"#/$defs/points"}],"required":["pressures","simulatePressure"],"properties":{"type":{"const":"freedraw"},"simulatePressure":{"type":"boolean"},
      "pressures":{"type":"array","items":{"type":"number","minimum":0,"maximum":1}}}}
  ],
  "$defs":{
    "id":{"type":"string","minLength":1}, "nullableID":{"type":["null","string"],"minLength":1},
    "nonnegative":{"type":"number","minimum":0},"positive":{"type":"number","exclusiveMinimum":0},
    "pair":{"type":"array","minItems":2,"maxItems":2,"items":{"type":"number"}},
    "points":{"required":["points"],"properties":{"points":{"type":"array","minItems":1,"items":{"$ref":"#/$defs/pair"}},"lastCommittedPoint":{"anyOf":[{"type":"null"},{"$ref":"#/$defs/pair"}]}}},
    "linear":{"allOf":[{"$ref":"#/$defs/points"}],"required":["startBinding","endBinding","startArrowhead","endArrowhead"],"properties":{
      "startBinding":{"$ref":"#/$defs/binding"},"endBinding":{"$ref":"#/$defs/binding"},"startArrowhead":{"$ref":"#/$defs/arrowhead"},"endArrowhead":{"$ref":"#/$defs/arrowhead"}}},
    "binding":{"type":["object","null"],"required":["elementId","fixedPoint","mode"],"additionalProperties":false,"properties":{"elementId":{"type":"string"},"fixedPoint":{"$ref":"#/$defs/pair"},"mode":{"enum":["inside","orbit","skip"]}}},
    "arrowhead":{"enum":[null,"arrow","bar","circle","circle_outline","triangle","triangle_outline","diamond","diamond_outline","cardinality_one","cardinality_many","cardinality_one_or_many","cardinality_exactly_one","cardinality_zero_or_one","cardinality_zero_or_many"]},
    "segment":{"type":"object","required":["index","start","end"],"additionalProperties":false,"properties":{"index":{"type":"integer","minimum":1},"start":{"$ref":"#/$defs/pair"},"end":{"$ref":"#/$defs/pair"}}},
    "crop":{"type":["object","null"],"required":["x","y","width","height","naturalWidth","naturalHeight"],"additionalProperties":false,"properties":{
      "x":{"type":"number"},"y":{"type":"number"},"width":{"$ref":"#/$defs/positive"},"height":{"$ref":"#/$defs/positive"},"naturalWidth":{"$ref":"#/$defs/positive"},"naturalHeight":{"$ref":"#/$defs/positive"}}},
    "generation":{"type":"object","required":["status"],"properties":{"status":{"enum":["pending","done","error"]}},"allOf":[
      {"if":{"properties":{"status":{"const":"done"}}},"then":{"required":["html"],"properties":{"html":{"type":"string"}}}},
      {"if":{"properties":{"status":{"const":"error"}}},"then":{"required":["code"],"properties":{"code":{"type":"string"},"message":{"type":"string"}}}}]}
  }
}`

type SceneImport struct {
	Elements      []json.RawMessage    `json:"elements"`
	TargetFileIDs map[string]uuid.UUID `json:"targetFileIDs"`
}

// DecodeImportElements checks the whole export before Core stages assets or Collab edits a room.
func DecodeImportElements(rawElements []json.RawMessage) ([]ycrdt.Object, map[string]struct{}, bool) {
	elements := make([]ycrdt.Object, 0, len(rawElements))
	byID := make(map[string]ycrdt.Object, len(rawElements))
	files := make(map[string]struct{})
	live := false
	for _, raw := range rawElements {
		element, ok := decodeImportElement(raw)
		id := ElementString(element, "id")
		if !ok || !byID[id].IsNil() {
			return nil, nil, false
		}
		elements = append(elements, element)
		byID[id] = element
		if ElementDeleted(element) {
			continue
		}
		live = true
		if ElementString(element, "type") == "image" {
			key := ElementString(element, "fileId")
			if key == "" {
				return nil, nil, false
			}
			files[key] = struct{}{}
		}
	}
	for _, element := range elements {
		if !validImportRelations(element, byID) {
			return nil, nil, false
		}
	}
	return elements, files, live
}

func decodeImportElement(raw json.RawMessage) (ycrdt.Object, bool) {
	var tree any
	var element ycrdt.Object
	if json.Unmarshal(raw, &tree) != nil || importElementSchema.Validate(tree) != nil || json.Unmarshal(raw, &element) != nil ||
		!ValidOrderKey(ElementString(element, "index")) {
		return element, false
	}
	seen := make(map[string]bool)
	hasText := false
	for _, edge := range BoundElements(element) {
		id, text := ElementString(edge, "id"), ElementString(edge, "type") == "text"
		if seen[id] || (text && hasText) {
			return element, false
		}
		seen[id], hasText = true, hasText || text
	}
	if ElementString(element, "type") == "arrow" && !validImportElbow(element) {
		return element, false
	}
	return element, true
}

func validImportElbow(e ycrdt.Object) bool {
	points := e.GetOr("points").([]any)
	for i, current := range points[1:] {
		p, q := current.([]any), points[i].([]any)
		if e.GetOr("elbowed").(bool) && math.Abs(p[0].(float64)-q[0].(float64)) >= 1 && math.Abs(p[1].(float64)-q[1].(float64)) >= 1 {
			return false
		}
	}
	segments, _ := e.GetOr("fixedSegments").([]any)
	for _, segment := range segments {
		if segment.(ycrdt.Object).GetOr("index").(float64) >= float64(len(points)) {
			return false
		}
	}
	return true
}

func validImportRelations(e ycrdt.Object, byID map[string]ycrdt.Object) bool {
	id := ElementString(e, "id")
	target := func(ref string) ycrdt.Object {
		next := byID[ref]
		if ref == id || ElementDeleted(next) {
			return ycrdt.Object{}
		}
		return next
	}
	for _, edge := range BoundElements(e) {
		if ElementString(edge, "type") == "text" {
			if text := byID[ElementString(edge, "id")]; !text.IsNil() && ElementString(text, "index") <= ElementString(e, "index") {
				return false
			}
		}
	}
	if ElementDeleted(e) {
		return true
	}
	if !validImportParents(e, id, target) {
		return false
	}
	return validImportBindings(e, id, target) && validImportEndpoints(e, id, target)
}

func validImportBindings(e ycrdt.Object, elementKey string, target func(string) ycrdt.Object) bool {
	for _, edge := range BoundElements(e) {
		bound := target(ElementString(edge, "id"))
		kind := ElementString(edge, "type")
		if ElementString(bound, "type") != kind || (kind == "text" && ElementString(bound, "containerId") != elementKey) ||
			(kind == "arrow" && importEndpoint(bound, "startBinding") != elementKey && importEndpoint(bound, "endBinding") != elementKey) {
			return false
		}
	}
	return true
}

func validImportParents(e ycrdt.Object, elementKey string, target func(string) ycrdt.Object) bool {
	if ref := ElementString(e, "frameId"); ref != "" {
		frame := target(ref)
		if !slices.Contains([]string{"frame", "magicframe"}, ElementString(frame, "type")) || ElementString(frame, "frameId") != "" {
			return false
		}
	}
	if ref := ElementString(e, "containerId"); ref != "" {
		container := target(ref)
		if !slices.Contains([]string{"rectangle", "ellipse", "diamond", "arrow"}, ElementString(container, "type")) || !hasImportEdge(container, elementKey, "text") {
			return false
		}
	}
	return true
}

func validImportEndpoints(e ycrdt.Object, elementKey string, target func(string) ycrdt.Object) bool {
	for _, key := range []string{"startBinding", "endBinding"} {
		if binding, ok := e.GetOr(key).(ycrdt.Object); ok {
			endpoint := target(ElementString(binding, "elementId"))
			kind := ElementString(endpoint, "type")
			bindable := slices.Contains([]string{"rectangle", "ellipse", "diamond", "image", "iframe", "embeddable", "frame", "magicframe"}, kind) ||
				(kind == "text" && ElementString(endpoint, "containerId") == "")
			if !bindable || !hasImportEdge(endpoint, elementKey, "arrow") {
				return false
			}
		}
	}
	return true
}

func BoundElements(e ycrdt.Object) []ycrdt.Object {
	list, _ := e.GetOr("boundElements").([]any)
	result := make([]ycrdt.Object, len(list))
	for i, edge := range list {
		result[i] = edge.(ycrdt.Object)
	}
	return result
}

func hasImportEdge(e ycrdt.Object, elementKey, kind string) bool {
	return slices.ContainsFunc(BoundElements(e), func(edge ycrdt.Object) bool {
		return ElementString(edge, "id") == elementKey && ElementString(edge, "type") == kind
	})
}

func importEndpoint(e ycrdt.Object, key string) string {
	binding, _ := e.GetOr(key).(ycrdt.Object)
	return ElementString(binding, "elementId")
}

func ElementString(e ycrdt.Object, key string) string {
	v, _ := e.GetOr(key).(string)
	return v
}

func ElementDeleted(e ycrdt.Object) bool {
	v, _ := e.GetOr("isDeleted").(bool)
	return v
}

func ValidOrderKey(key string) bool {
	if len(key) < 2 || key == "A"+strings.Repeat("0", 26) {
		return false
	}
	var n int
	switch head := key[0]; {
	case head >= 'a' && head <= 'z':
		n = int(head-'a') + 2
	case head >= 'A' && head <= 'Z':
		n = int('Z'-head) + 2
	default:
		return false
	}
	return len(key) >= n && (len(key) == n || key[len(key)-1] != '0') && strings.IndexFunc(key, func(c rune) bool {
		return !strings.ContainsRune("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", c)
	}) == -1
}
