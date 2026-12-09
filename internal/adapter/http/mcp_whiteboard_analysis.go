package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type sceneElement struct {
	ID                           app.WhiteboardElementID
	Type, Text                   string
	X, Y, Width, Height          *float64
	FontSize                     *float64
	StrokeColor, BackgroundColor *string
	ContainerID                  *app.WhiteboardElementID
	GroupIDs                     []app.WhiteboardElementID
	StartBinding, EndBinding     *struct{ ElementID app.WhiteboardElementID }
}

func callAnalyzeWhiteboard(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	var input struct {
		WhiteboardID uuid.UUID
		AnalysisType string
	}
	input.AnalysisType = "summary"
	if _, err := app.DecodeStrictJSON(arguments, &input, "whiteboardId", "analysisType"); err != nil ||
		input.WhiteboardID == uuid.Nil || !slices.Contains([]string{"summary", "elements", "text", "structure", "semantic"}, input.AnalysisType) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	board, err := readMCPBoard(ctx, svc, input.WhiteboardID)
	if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
		return mcpToolFailure(w, "FORBIDDEN", mcpReadTarget)
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	scene, err := svc.Scenes.ReadWhiteboardScene(ctx, board.ID)
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	elements := make([]sceneElement, len(scene.Elements))
	for i, raw := range scene.Elements {
		if err := json.Unmarshal(raw, &elements[i]); err != nil {
			return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
		}
	}
	return mcpJSONResult(w, analyzeScene(input.AnalysisType, board, elements, len(scene.Files)), false, mcpReadRetry)
}

func (e sceneElement) geometry() map[string]any {
	row := map[string]any{"id": e.ID}
	for name, n := range map[string]*float64{"x": e.X, "y": e.Y, "width": e.Width, "height": e.Height} {
		if n != nil {
			row[name] = *n
		}
	}
	return row
}

func (e sceneElement) bounds() (x, y, width, height float64) {
	var zero float64
	return *cmp.Or(e.X, &zero), *cmp.Or(e.Y, &zero), *cmp.Or(e.Width, &zero), *cmp.Or(e.Height, &zero)
}

func analyzeScene(mode string, board *app.NodeHeader, elements []sceneElement, images int) map[string]any {
	switch mode {
	case "structure":
		return sceneStructure(elements)
	case "semantic":
		return sceneSemantics(board, elements, images)
	}
	rows := make([]map[string]any, 0)
	texts := make([]string, 0)
	counts := make(map[string]int)
	length := 0
	for _, element := range elements {
		counts[element.Type]++
		switch {
		case mode == "elements":
			row := element.geometry()
			row["type"] = element.Type
			if element.StrokeColor != nil {
				row["strokeColor"] = element.StrokeColor
			}
			if element.BackgroundColor != nil {
				row["backgroundColor"] = element.BackgroundColor
			}
			if element.Type == "text" {
				row["text"], row["fontSize"], row["containerId"] = element.Text, element.FontSize, element.ContainerID
			}
			rows = append(rows, row)
		case element.Type == "text" && element.Text != "":
			if mode == "text" {
				row := element.geometry()
				delete(row, "width")
				delete(row, "height")
				row["text"], row["fontSize"] = element.Text, element.FontSize
				rows = append(rows, row)
			}
			texts = append(texts, element.Text)
			length += len(utf16.Encode([]rune(element.Text)))
		}
	}
	switch mode {
	case "elements":
		return map[string]any{"elements": rows, "count": len(rows)}
	case "text":
		return map[string]any{"textContent": rows, "allText": strings.Join(texts, "\n\n"), "count": len(rows)}
	default:
		return map[string]any{"profile": map[string]any{"displayName": board.DisplayName, "description": board.Description},
			"statistics": map[string]any{"totalElements": len(elements), "elementTypes": counts, "textElements": len(texts), "totalTextLength": length, "imageCount": images},
			"hasContent": len(elements) > 0}
	}
}

func sceneStructure(elements []sceneElement) map[string]any {
	byType := make(map[string][]map[string]any)
	var bounds map[string]float64
	if len(elements) > 0 {
		x, y := math.Inf(1), math.Inf(1)
		right, bottom := math.Inf(-1), math.Inf(-1)
		for _, element := range elements {
			byType[element.Type] = append(byType[element.Type], element.geometry())
			left, top, width, height := element.bounds()
			x, y = min(x, left), min(y, top)
			right, bottom = max(right, left+width), max(bottom, top+height)
		}
		bounds = map[string]float64{"x": x, "y": y, "width": right - x, "height": bottom - y}
	}
	return map[string]any{"elementsByType": byType, "boundingBox": bounds, "typeCount": len(byType)}
}

type sceneConnection struct {
	FromID   app.WhiteboardElementID `json:"fromId"`
	ToID     app.WhiteboardElementID `json:"toId"`
	FromText string                  `json:"fromText,omitempty"`
	ToText   string                  `json:"toText,omitempty"`
}

func sceneConnections(elements []sceneElement, groupLabels map[app.WhiteboardElementID]int) ([]sceneConnection, func(sceneElement) string) {
	indices := make(map[app.WhiteboardElementID]int, len(elements))
	for i, element := range elements {
		indices[element.ID] = i
	}
	label := func(element sceneElement) string {
		if element.Type == "text" && element.Text != "" {
			return strings.TrimSpace(element.Text)
		}
		first := len(elements)
		for _, group := range element.GroupIDs {
			if index, exists := groupLabels[group]; exists {
				first = min(first, index)
			}
		}
		if first < len(elements) {
			return strings.TrimSpace(elements[first].Text)
		}
		return ""
	}
	var connections []sceneConnection
	for _, element := range elements {
		if element.Type != "arrow" || element.StartBinding == nil || element.EndBinding == nil {
			continue
		}
		from, hasFrom := indices[element.StartBinding.ElementID]
		to, hasTo := indices[element.EndBinding.ElementID]
		if hasFrom && hasTo {
			connections = append(connections, sceneConnection{elements[from].ID, elements[to].ID, label(elements[from]), label(elements[to])})
		}
	}
	return connections, label
}

func sceneSemantics(board *app.NodeHeader, elements []sceneElement, images int) map[string]any {
	texts, counts := make([]string, 0), make(map[string]int)
	groupLabels := make(map[app.WhiteboardElementID]int)
	for i, element := range elements {
		counts[element.Type]++
		if element.Type != "text" || element.Text == "" {
			continue
		}
		if text := strings.TrimSpace(element.Text); text != "" {
			texts = append(texts, text)
		}
		for _, group := range element.GroupIDs {
			if _, exists := groupLabels[group]; !exists {
				groupLabels[group] = i
			}
		}
	}
	connections, label := sceneConnections(elements, groupLabels)
	clusters := sceneClusters(elements, label)
	stats := map[string]any{"elements": len(elements), "types": counts, "textCount": len(texts), "connectionCount": len(connections), "clusterCount": len(clusters)}
	result := map[string]any{"title": cmp.Or(*cmp.Or(board.DisplayName, new(string)), "Untitled"),
		"texts": texts, "stats": stats, "hint": sceneHint(counts, len(connections), len(clusters))}
	if board.Description != nil && *board.Description != "" {
		result["description"] = board.Description
	}
	if images != 0 {
		stats["images"] = images
	}
	if len(connections) != 0 {
		result["connections"] = connections
	}
	if len(clusters) != 0 {
		result["clusters"] = clusters
	}
	return result
}

type sceneClusterID string

type sceneCluster struct {
	ID           sceneClusterID            `json:"id"`
	Centroid     map[string]float64        `json:"centroid"`
	Elements     []app.WhiteboardElementID `json:"elements"`
	Texts        []string                  `json:"texts"`
	ElementCount int                       `json:"elementCount"`
}

func sceneClusters(elements []sceneElement, label func(sceneElement) string) []sceneCluster {
	if len(elements) < 3 {
		return nil
	}
	type point struct{ x, y float64 }
	positions := make([]point, len(elements))
	low, high := point{math.Inf(1), math.Inf(1)}, point{math.Inf(-1), math.Inf(-1)}
	for i, element := range elements {
		x, y, width, height := element.bounds()
		p := point{x + width/2, y + height/2}
		positions[i] = p
		low, high = point{min(low.x, p.x), min(low.y, p.y)}, point{max(high.x, p.x), max(high.y, p.y)}
	}
	spread := max(high.x-low.x, high.y-low.y)
	if spread < 100 {
		return nil
	}
	size := spread / 5
	grid, order := make(map[point][]sceneElement), make([]point, 0)
	for i, p := range positions {
		cell := point{math.Floor((p.x - low.x) / size), math.Floor((p.y - low.y) / size)}
		if len(grid[cell]) == 0 {
			order = append(order, cell)
		}
		grid[cell] = append(grid[cell], elements[i])
	}
	clusters := make([]sceneCluster, 0)
	for _, cell := range order {
		items := grid[cell]
		if len(items) < 2 {
			continue
		}
		cluster := sceneCluster{ID: sceneClusterID("cluster_" + strconv.Itoa(len(clusters))), ElementCount: len(items), Texts: []string{},
			Centroid: map[string]float64{"x": math.Floor(low.x + (cell.x+.5)*size + .5), "y": math.Floor(low.y + (cell.y+.5)*size + .5)}}
		for _, element := range items {
			cluster.Elements = append(cluster.Elements, element.ID)
			if text := label(element); text != "" {
				cluster.Texts = append(cluster.Texts, text)
			}
		}
		clusters = append(clusters, cluster)
	}
	slices.SortStableFunc(clusters, func(a, b sceneCluster) int { return cmp.Compare(b.ElementCount, a.ElementCount) })
	return clusters[:min(len(clusters), 10)]
}

func sceneHint(types map[string]int, connections, clusters int) string {
	diagram := "connected diagram"
	if types["rectangle"] > 0 && types["arrow"] > 0 {
		diagram = "flowchart or process diagram"
	}
	var hints []string
	for _, rule := range []struct {
		matches bool
		hint    string
	}{
		{connections > 2, diagram},
		{types["ellipse"] > 0 && connections > 0, "possibly mind map or relationship diagram"},
		{clusters > 3, "grouped content areas"},
		{types["freedraw"] > 0 || types["line"] > 0, "hand-drawn elements"},
		{types["image"] > 0, "contains images"},
	} {
		if rule.matches {
			hints = append(hints, rule.hint)
		}
	}
	if len(hints) != 0 {
		return strings.Join(hints, ", ")
	}
	if types["text"] > 5 {
		return "text-heavy content"
	}
	return "visual collaboration artifact"
}
