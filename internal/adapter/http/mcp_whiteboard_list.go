package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// whiteboardListLimit is list_whiteboards' page maximum (S23-LIST-PAGE-500; the user, 2026-12-29): a larger limit is a full
// page of it and a cursor.
const whiteboardListLimit = 500

func callListWhiteboards(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	input := struct {
		Filter string
		Limit  int
		SortBy string
		Cursor *string
	}{Filter: "all_accessible", Limit: 20, SortBy: "recent"}
	if len(arguments) != 0 {
		if _, err := app.DecodeStrictJSON(arguments, &input, "filter", "limit", "sortBy", "cursor"); err != nil ||
			!slices.Contains([]string{"all_accessible", "my_contributions"}, input.Filter) ||
			!slices.Contains([]string{"recent", "oldest", "name"}, input.SortBy) {
			return mcpToolFailure(w, "VALIDATION", mcpArguments)
		}
	}
	limit := min(max(input.Limit, 1), whiteboardListLimit)
	page, err := svc.WhiteboardPage(ctx, input.SortBy, input.Filter == "my_contributions", limit, input.Cursor)
	if errors.Is(err, domain.ErrInvalid) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	boards := make([]map[string]any, 0, len(page.Rows))
	actor := app.ActorFrom(ctx).Effective
	for _, row := range page.Rows {
		boards = append(boards, whiteboardListItem(row.Candidate, row.Headers[row.Candidate.ID], row.Headers, actor, svc.PublicOrigin))
	}
	result := map[string]any{"whiteboards": boards, "summary": map[string]any{
		"totalFound": len(boards), "filter": input.Filter, "sortBy": input.SortBy, "userId": actor, "hasMore": page.NextCursor != nil,
	}}
	if page.NextCursor != nil {
		result["nextCursor"] = *page.NextCursor
	}
	return mcpJSONResult(w, result, false, mcpReadRetry)
}

func whiteboardListItem(candidate app.MCPBoardCandidate, board *app.NodeHeader, headers app.BootDocument, actor uuid.UUID, origin string) map[string]any {
	name := "Untitled Whiteboard"
	if board.DisplayName != nil && *board.DisplayName != "" {
		name = *board.DisplayName
	}
	item := map[string]any{"id": board.ID, "name": name, "createdBy": candidate.CreatedBy, "isMyContribution": candidate.CreatedBy == actor,
		"updatedDate": candidate.UpdatedAt, "createdDate": candidate.CreatedAt}
	if meta := board.Details.Meta; meta != nil && meta.Description != nil && *meta.Description != "" {
		teaser := *meta.Description
		if units := utf16.Encode([]rune(teaser)); len(units) > 200 {
			teaser = string(utf16.Decode(units[:200])) + "…"
		}
		item["description"] = teaser
	}
	if path := board.URL(headers); path != nil {
		item["url"] = strings.TrimRight(origin, "/") + *path
	}
	if board.ParentID != nil {
		parent := headers[*board.ParentID]
		if parent != nil && parent.Type == "post" {
			if parent.ParentID != nil {
				if callout := headers[*parent.ParentID]; callout != nil && callout.Type == "post" {
					parent = callout
				}
			}
			if parent.FaceVisible() {
				item["context"] = map[string]uuid.UUID{"calloutId": parent.ID}
			}
		}
	}
	return item
}
