package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type mcpContentMatch struct {
	Type        string     `json:"type"`
	ID          uuid.UUID  `json:"id"`
	DisplayName *string    `json:"displayName,omitempty"`
	Score       float64    `json:"score"`
	SpaceID     *uuid.UUID `json:"spaceId,omitempty"`
	CalloutID   *uuid.UUID `json:"calloutId,omitempty"`
	URL         string     `json:"url,omitempty"`
}

func callSearchContent(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	var input struct {
		Query string  `json:"query"`
		Limit float64 `json:"limit"`
	}
	if _, err := app.DecodeStrictJSON(arguments, &input, "query", "limit"); err != nil {
		return mcpToolFailure(w, "VALIDATION", "Set query to the words you want to find.")
	}
	terms, buckets, err := svc.Search.MCPContent(ctx, input.Query, input.Limit)
	if errors.Is(err, domain.ErrInvalid) {
		return mcpToolFailure(w, "VALIDATION", "Set query to the words you want to find.")
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", "Platform content search is unavailable. Use a tool that reads a known target.")
	}

	matches := []mcpContentMatch{}
	for _, bucket := range buckets {
		for _, hit := range bucket.Hits {
			if match, ok := contentSearchMatch(hit, bucket.Faces, svc.PublicOrigin); ok {
				matches = append(matches, match)
			}
		}
	}
	slices.SortStableFunc(matches, func(a, b mcpContentMatch) int { return cmp.Compare(b.Score, a.Score) })
	note := "Confirm the intended entity by id before acting on it."
	if len(matches) == 0 {
		note = "No matches. Search covers indexed profile text, post and memo content, and whiteboard scene text; it requires Elasticsearch to be configured."
	}
	return mcpJSONResult(w, map[string]any{"query": input.Query, "terms": terms, "totalMatches": len(matches), "matches": matches, "note": note}, false, mcpReadRetry)
}

func contentSearchMatch(hit app.SearchHit, faces app.BootDocument, origin string) (mcpContentMatch, bool) {
	face := faces[hit.ID]
	if !face.FaceVisible() {
		return mcpContentMatch{}, false
	}
	match := mcpContentMatch{Type: face.Type, ID: hit.ID, DisplayName: face.DisplayName, Score: hit.Score,
		SpaceID: visibleSearchID(hit.Space, faces), CalloutID: visibleSearchID(hit.ParentPost, faces)}
	switch face.Type {
	case "space":
		match.SpaceID = &match.ID
		if face.Details.Depth != nil && *face.Details.Depth > 0 {
			match.Type = "subspace"
		}
	case "post":
		if hit.ParentPost == nil {
			match.Type, match.CalloutID = "callout", &match.ID
		}
	case "document":
		if face.Document == nil {
			return mcpContentMatch{}, false
		}
		switch face.Document.DocType {
		case "richtext":
			match.Type = "memo"
		case "excalidraw":
			match.Type = "whiteboard"
		default:
			match.Type, face = "collabora_document", nil
			if match.CalloutID != nil {
				face = faces[*match.CalloutID]
			}
		}
	}
	if path := face.URL(faces); path != nil && origin != "" {
		match.URL = strings.TrimRight(origin, "/") + *path
	}
	return match, true
}

func visibleSearchID(id *uuid.UUID, faces app.BootDocument) *uuid.UUID {
	if id != nil && faces[*id].FaceVisible() {
		return id
	}
	return nil
}
