package whiteboardrender

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"

	yjs "github.com/antst/go-yjs/crdt"
	rough "github.com/d2lang/rough-go"

	"github.com/alkem-io/server-go/internal/logging"
)

type savedElement struct {
	ID, Index, Type, FileID, StrokeColor, BackgroundColor, StrokeStyle, FillStyle string
	X, Y, Width, Height, Angle, Seed, StrokeWidth, Roughness, Opacity             float64
	Text, TextAlign, Link                                                         string
	FrameID, ContainerID, Name, EndArrowhead, StartArrowhead                      string
	Points                                                                        []rough.Point
	Pressures                                                                     []float64
	GroupIds                                                                      []string
	Scale                                                                         [2]float64
	Crop                                                                          *imageCrop
	fontCSS                                                                       string
	SimulatePressure, Elbowed                                                     bool
	FontFamily                                                                    int
	FontSize, LineHeight                                                          float64
	Roundness                                                                     *roundness
}

type roundness struct {
	Type  int
	Value *float64
}

// Browser-family numbers and hhea metrics from bundledFontFaces.ts and
// font-metadata.ts. Helvetica is local-only in the oracle; previews use the
// bundled deterministic equivalent, Liberation Sans.
type face struct {
	name, file string
	vertical   float64
}

var fontFaces = map[int]face{
	1:  {"Virgil", "Virgil/Virgil-Regular.woff2", .512},
	2:  {"Liberation Sans", "", 1106.0 / 2048},
	3:  {"Cascadia Code", "Cascadia/CascadiaCode-Regular.woff2", 1420.0 / 2048},
	5:  {"Excalifont", "Excalifont/Excalifont-Regular-a88b72a24fb54c9f94e3b5fdaa7481c9.woff2", .512},
	6:  {"Nunito", "Nunito/Nunito-Regular-XRXI3I6Li01BKofiOc5wtlZ2di8HDIkhdTQ3j6zbXWjgeg.woff2", .658},
	7:  {"Lilita One", "Lilita/Lilita-Regular-i7dPIFZ9Zz-WBtRtedDbYEF8RXi4EwQ.woff2", .703},
	8:  {"Comic Shanns", "ComicShanns/ComicShanns-Regular-279a7b317d12eb88de06167bd672b4b4.woff2", .5},
	9:  {"Liberation Sans", "", 1420.0 / 2048},
	10: {"Assistant", "Assistant/Assistant-Regular.woff2", 734.0 / 2048},
}

func (r *roundness) radius(size float64) float64 {
	switch r.Type {
	case 1, 2:
		return size / 4
	case 3:
		if r.Value != nil {
			return min(size/4, *r.Value)
		}
		return min(size/4, 32)
	default:
		panic("unknown saved roundness")
	}
}

type imageCrop struct {
	X, Y, Width, Height, NaturalWidth, NaturalHeight float64
}

func decodeSceneElement(node *yjs.YMap) (savedElement, error) {
	var element savedElement
	encoded, err := json.Marshal(node.ToJSON())
	if err != nil {
		return element, err
	}
	err = json.Unmarshal(encoded, &element)
	return element, err
}

// ElementBounds reads the same scene geometry as the preview without loading
// assets or painting. Live edits use it to place additions below existing work.
func ElementBounds(node *yjs.YMap) (bounds [4]float64, err error) {
	defer func() {
		if recover() != nil {
			err = ErrInvalidScene
		}
	}()
	element, err := decodeSceneElement(node)
	if err != nil {
		return bounds, err
	}
	left, top, right, bottom := elementBounds(element)
	bounds = [4]float64{left, top, right, bottom}
	for _, coordinate := range bounds {
		if math.IsNaN(coordinate) || math.IsInf(coordinate, 0) {
			return bounds, ErrInvalidScene
		}
	}
	return bounds, nil
}

func savedElements(doc *yjs.Doc, report func(error)) []savedElement {
	var out []savedElement
	scene := doc.GetMap("elements")
	live, pointCount := 0, 0
	roughWork := 0.0
	for _, val := range scene.Entries() {
		node, _ := val.(*yjs.YMap)
		if node != nil {
			if deleted, _ := node.Get("isDeleted").(bool); deleted {
				continue
			}
		}
		live++
		if live > maxLiveElements {
			panic(logging.Diagnostic("saved scene exceeds the 10,000-live-element bound"))
		}
		e, err := readSavedElement(node)
		if err != nil {
			if report == nil {
				panic(err)
			}
			report(err)
			continue
		}
		pointCount += len(e.Points) + len(e.Pressures)
		if pointCount > 160000 {
			panic(logging.Diagnostic("saved scene exceeds the points/pressure bound"))
		}
		roughWork += roughWorkEstimate(e)
		if roughWork > 600000 {
			panic(logging.Diagnostic("saved scene exceeds the pattern work bound"))
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b savedElement) int {
		if order := cmp.Compare(a.Index, b.Index); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func readSavedElement(node *yjs.YMap) (savedElement, error) {
	if node == nil {
		return savedElement{}, logging.Diagnostic("expected nested saved element map")
	}
	e, err := decodeSceneElement(node)
	if err != nil {
		return e, logging.Diagnostic("decode saved whiteboard element")
	}
	if e.Index == "" || !validPlane(e) {
		return e, logging.Diagnostic("invalid saved geometry or index")
	}
	if _, ok := fontFaces[e.FontFamily]; e.Type == "text" && !ok {
		return e, logging.Diagnostic("unknown saved font family")
	}
	return e, nil
}
