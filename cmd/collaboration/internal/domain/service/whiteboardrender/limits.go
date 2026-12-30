package whiteboardrender

import (
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var paintColor = regexp.MustCompile(`^(#[0-9a-fA-F]{3,8}|[a-zA-Z]{1,24}|rgba?\([0-9.,% /]+\)|hsla?\([0-9.,% /]+\))$`)

// svgNumber is a number as the rasterizer reads one, at the start of a length or among a viewBox's values.
var svgNumber = regexp.MustCompile(`[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?`)

// svgSize is a vector's raster size at scale 1 as the rasterizer derives it, read from the root without rendering: its width
// and height in pixels, each defaulting to the viewBox's and a percentage taken of it, rounded up from float32. ok is false
// when the root gives no positive size below 2^31 pixels a side; the rasterizer refuses the first case itself.
func svgSize(src string) (size image.Point, ok bool) {
	decoder := xml.NewDecoder(strings.NewReader(src))
	for {
		token, err := decoder.Token()
		if err != nil {
			return image.Point{}, false
		}
		root, isRoot := token.(xml.StartElement)
		if !isRoot {
			continue
		}
		attrs := map[string]string{}
		for _, a := range root.Attr {
			if a.Name.Space == "" {
				attrs[a.Name.Local] = a.Value
			}
		}
		var box [2]float64 // the viewBox's width and height, 0 when it has none
		if v := svgNumber.FindAllString(attrs["viewBox"], 4); len(v) == 4 {
			box[0], _ = strconv.ParseFloat(v[2], 64)
			box[1], _ = strconv.ParseFloat(v[3], 64)
			if !(box[0] > 0 && box[1] > 0) {
				box = [2]float64{}
			}
		}
		w, okW := svgLength(attrs["width"], box[0])
		h, okH := svgLength(attrs["height"], box[1])
		pw, ph := math.Ceil(float64(float32(w))), math.Ceil(float64(float32(h)))
		if !okW || !okH || !(pw >= 1 && pw < 1<<31) || !(ph >= 1 && ph < 1<<31) {
			return image.Point{}, false
		}
		return image.Pt(int(pw), int(ph)), true
	}
}

// svgLength is a root length in pixels, with the rasterizer's units: CSS's 96 pixels an inch, a 16-pixel em, an unknown unit
// read as pixels, and an absent length or a percentage taken of the viewBox side.
func svgLength(value string, box float64) (float64, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return box, box > 0
	}
	loc := svgNumber.FindStringIndex(value)
	if loc == nil || loc[0] != 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(value[:loc[1]], 64)
	if err != nil {
		return 0, false
	}
	switch strings.TrimSpace(value[loc[1]:]) {
	case "pt":
		return v * 96 / 72, true
	case "pc":
		return v * 16, true
	case "mm":
		return v * 96 / 25.4, true
	case "cm":
		return v * 96 / 2.54, true
	case "in":
		return v * 96, true
	case "em":
		return v * 16, true
	case "ex":
		return v * 8, true
	case "%":
		return v / 100 * box, box > 0
	}
	return v, true
}

// XML parsing is intentionally stricter than browser input recovery.
// Unsupported asset paint fails visibly before the renderer is called.
func checkAssetSVG(src string) error {
	decoder := xml.NewDecoder(strings.NewReader(src))
	nodes, depth := 0, 0
	for {
		raw, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch t := raw.(type) {
		case xml.StartElement:
			nodes++
			depth++
			if err := checkSVGElement(t, depth == 1, nodes == 1); err != nil {
				return err
			}
		case xml.EndElement:
			depth--
		default:
			if err := checkSVGOther(t, depth, nodes); err != nil {
				return err
			}
		}
	}
	if nodes == 0 || depth != 0 {
		return errors.New("asset SVG has no complete root")
	}
	return nil
}

func checkSVGOther(raw xml.Token, depth, nodes int) error {
	switch t := raw.(type) {
	case xml.Directive:
		return errors.New("asset SVG XML directives are disabled")
	case xml.ProcInst:
		if t.Target != "xml" || nodes != 0 {
			return errors.New("asset SVG processing instructions are disabled")
		}
	case xml.CharData:
		if depth == 0 && len(strings.TrimSpace(string(t))) != 0 {
			return errors.New("unexpected content outside SVG")
		}
	}
	return nil
}

func checkSVGElement(t xml.StartElement, root, first bool) error {
	const svgNS = "http://www.w3.org/2000/svg"
	if t.Name.Space != "" && t.Name.Space != svgNS || root && (!first || t.Name.Local != "svg") {
		return errors.New("asset is not one SVG tree")
	}
	switch t.Name.Local {
	case "svg", "title", "desc", "g", "defs", "symbol", "use", "path", "rect", "circle",
		"ellipse", "line", "polyline", "polygon", "clipPath", "linearGradient", "radialGradient",
		"stop", "mask", "pattern", "marker":
	default:
		return fmt.Errorf("unsupported asset SVG node %q", t.Name.Local)
	}
	for _, a := range t.Attr {
		if err := checkSVGAttr(a); err != nil {
			return err
		}
	}
	return nil
}

func checkSVGAttr(a xml.Attr) error {
	name := strings.ToLower(a.Name.Local)
	value := strings.TrimSpace(a.Value)
	switch {
	case strings.HasPrefix(name, "on"), a.Name.Space == "http://www.w3.org/XML/1998/namespace" && name == "base":
		return errors.New("unsafe asset SVG attribute")
	case name == "href" && (!strings.HasPrefix(value, "#") || len(value) < 2):
		return errors.New("external asset SVG reference")
	case name == "style" && strings.ContainsAny(value, `\@`):
		return errors.New("unsupported inline asset style")
	case !localPaint(value):
		return errors.New("external asset SVG paint")
	default:
		return nil
	}
}

func localPaint(value string) bool {
	rest := strings.ToLower(value)
	for {
		_, ref, found := strings.Cut(rest, "url(")
		if !found {
			return true
		}
		ref, tail, ok := strings.Cut(ref, ")")
		ref = strings.Trim(strings.TrimSpace(ref), "`'\"")
		if !ok || !strings.HasPrefix(ref, "#") || len(ref) < 2 {
			return false
		}
		rest = tail
	}
}

func validPlane(e savedElement) bool {
	// Coordinates, rough parameters and freehand points are independent of the
	// raster dimensions. Validate them before calling geometry implementations.
	for _, v := range []float64{e.X, e.Y, e.Width, e.Height, e.Angle, e.StrokeWidth} {
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 1e6 {
			return false
		}
	}
	if !validPaint(e) {
		return false
	}
	for _, p := range e.Points {
		if math.Abs(p[0]) > 1e6 || math.Abs(p[1]) > 1e6 {
			return false
		}
	}
	return true
}

func validPaint(e savedElement) bool {
	return e.Width >= 0 && e.Height >= 0 && e.StrokeWidth >= 0 && e.StrokeWidth <= 128 &&
		e.Roughness >= 0 && e.Roughness <= 2.5 && e.Opacity >= 0 && e.Opacity <= 100 &&
		paintColor.MatchString(e.StrokeColor) && paintColor.MatchString(e.BackgroundColor)
}
