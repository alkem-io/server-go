package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type contributionKind struct{ wire, stored, fallbackTitle, plural string }

var contributionKinds = []contributionKind{
	{"post", "text", "Untitled Post", "posts"},
	{"whiteboard", "excalidraw", "Untitled Whiteboard", "whiteboards"},
	{"link", "link", "Untitled Link", "links"},
	{"memo", "richtext", "Untitled Memo", "memos"},
}

// contributionsLimit is analyze_contributions' page maximum (S23-LIST-PAGE-500; the user, 2026-12-29): a larger limit is a
// full page of it and a cursor.
const contributionsLimit = 500

func callAnalyzeContributions(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	input := struct {
		Scope, AnalysisType string
		Limit               int32
		ContributionTypes   []string
		Cursor              *string
	}{AnalysisType: "summary", Limit: 20}
	if _, err := app.DecodeStrictJSON(arguments, &input, "scope", "analysisType", "limit", "contributionTypes", "cursor"); err != nil ||
		!slices.Contains([]string{"summary", "content", "semantic"}, input.AnalysisType) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	var kinds []string
	if len(input.ContributionTypes) == 0 {
		for _, kind := range contributionKinds {
			kinds = append(kinds, kind.stored)
		}
	}
	for _, requested := range input.ContributionTypes {
		index := slices.IndexFunc(contributionKinds, func(kind contributionKind) bool { return kind.wire == requested })
		if index < 0 {
			return mcpToolFailure(w, "VALIDATION", mcpArguments)
		}
		kinds = append(kinds, contributionKinds[index].stored)
	}
	scope, query, err := contributionScope(ctx, svc.Boot, input.Scope)
	switch {
	case errors.Is(err, domain.ErrInvalid):
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	case errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrNotFound):
		return mcpToolFailure(w, "FORBIDDEN", mcpReadTarget)
	case err != nil:
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	slices.Sort(kinds)
	query.Kinds = slices.Compact(kinds)
	page, err := svc.ContributionPage(ctx, query, scope, min(max(input.Limit, 1), contributionsLimit), input.Cursor)
	if errors.Is(err, domain.ErrInvalid) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	actor := app.ActorFrom(ctx).Effective
	items := make([]contributionItem, 0, len(page.Rows))
	for _, row := range page.Rows {
		items = append(items, projectContribution(row.Candidate, row.Headers[row.Candidate.ID], row.Headers, actor))
	}
	result := analyzeContributions(input.AnalysisType, scope, actor, items)
	result["hasMore"] = page.NextCursor != nil
	if page.NextCursor != nil {
		result["nextCursor"] = *page.NextCursor
	}
	return mcpJSONResult(w, result, false, mcpReadRetry)
}

func contributionScope(ctx context.Context, boot *app.BootService, raw string) (string, app.MCPContributionQuery, error) {
	var query app.MCPContributionQuery
	if raw == "my_contributions" {
		return raw, query, nil
	}
	scope, target, _ := strings.Cut(raw, ":")
	kind := map[string]string{"space": "space", "callout": "post"}[scope]
	if kind == "" || target == "" || strings.ContainsAny(target, "/%?#") {
		return "", query, domain.ErrInvalid
	}
	id, parseErr := uuid.Parse(target)
	sel := app.SpaceSelection{Fields: []string{"id"}}
	var node *app.NodeHeader
	var err error
	switch {
	case parseErr == nil:
		node, _, err = boot.Node(ctx, id, sel)
	case scope == "space":
		resolution, resolveErr := boot.ResolveSpace(ctx, "/"+target, sel)
		if resolveErr == nil {
			node = resolution.Node
		}
		err = resolveErr
	default:
		return "", query, domain.ErrInvalid
	}
	if err != nil {
		return "", query, err
	}
	if !node.FaceVisible() || node.Type != kind {
		return "", query, domain.ErrNotFound
	}
	if scope == "callout" {
		if !node.Has("READ") {
			return "", query, domain.ErrNotFound
		}
		query.Callout = &node.ID
	} else {
		query.Space = &node.ID
	}
	return scope + ":" + node.ID.String(), query, nil
}

type contributionItem struct {
	row                                   app.MCPContributionCandidate
	kind                                  contributionKind
	wire                                  map[string]any
	title, description, postText, callout string
}

func projectContribution(row app.MCPContributionCandidate, post *app.NodeHeader, headers app.BootDocument, actor uuid.UUID) contributionItem {
	kind := contributionKinds[slices.IndexFunc(contributionKinds, func(kind contributionKind) bool { return kind.stored == row.Kind })]
	item := contributionItem{row: row, kind: kind, wire: map[string]any{"id": row.ID, "type": kind.wire, "createdBy": row.CreatedBy,
		"isMyContribution": row.CreatedBy == actor, "createdDate": row.CreatedAt, "updatedDate": row.UpdatedAt}}
	if parent := headers[row.CalloutID]; parent.FaceVisible() {
		context := map[string]any{"calloutId": parent.ID}
		if parent.DisplayName != nil {
			item.callout = *parent.DisplayName
			context["calloutName"] = item.callout
		}
		item.wire["context"] = context
	}
	if link, ok := post.Details.Content.(app.ActorLink); ok {
		item.wire["content"] = map[string]any{"uri": link.URI}
	}
	if post.DisplayName != nil {
		item.wire["title"], item.title = post.DisplayName, *post.DisplayName
	}
	if meta := post.Details.Meta; meta != nil && meta.Description != nil {
		item.wire["description"], item.description = meta.Description, *meta.Description
	}
	if kind.wire == "post" {
		count := 0
		if row.HasComments {
			count = 1
		}
		content := map[string]any{"commentCount": count}
		if description, ok := item.wire["description"]; ok {
			content["postContent"], item.postText = description, item.description
		}
		item.wire["content"] = content
	}
	return item
}

func analyzeContributions(mode, scope string, actor uuid.UUID, items []contributionItem) map[string]any {
	counts, callouts := map[string]int{}, map[uuid.UUID]bool{}
	result := map[string]any{"userId": actor}
	mine := 0
	rows := make([]map[string]any, 0, len(items))
	for _, item := range items {
		counts[item.kind.wire]++
		callouts[item.row.CalloutID] = true
		if item.row.CreatedBy == actor {
			mine++
		}
		rows = append(rows, item.wire)
	}
	switch mode {
	case "summary":
		recent := make([]map[string]any, 0, 5)
		for _, item := range items[:min(5, len(items))] {
			recent = append(recent, map[string]any{"id": item.row.ID, "type": item.wire["type"], "title": cmp.Or(item.title, item.kind.fallbackTitle), "updatedDate": item.row.UpdatedAt})
		}
		result["scope"], result["recentActivity"] = scope, recent
		result["summary"] = map[string]any{"totalContributions": len(items), "byType": counts, "uniqueCallouts": len(callouts), "myContributions": mine}
	case "content":
		result["totalAnalyzed"], result["contributions"] = len(items), rows
	case "semantic":
		return semanticContributions(actor, items, counts, mine)
	}
	return result
}

func semanticContributions(actor uuid.UUID, items []contributionItem, counts map[string]int, mine int) map[string]any {
	rows := make([]map[string]any, 0, len(items))
	texts := make([]string, 0, 50)
	for _, item := range items {
		part := []string{item.title, item.postText}
		part = slices.DeleteFunc(part, func(text string) bool { return text == "" })
		row := map[string]any{"id": item.row.ID, "type": item.kind.wire, "isMyContribution": item.row.CreatedBy == actor, "texts": part}
		if title, found := item.wire["title"]; found {
			row["title"] = title
		}
		if item.callout != "" {
			row["context"] = map[string]string{"callout": item.callout}
		}
		rows = append(rows, row)
		for _, text := range []string{item.title, item.description, item.postText} {
			if text != "" {
				texts = append(texts, text)
			}
		}
	}
	hints := make([]string, 0, 5)
	for _, kind := range contributionKinds {
		if n := counts[kind.wire]; n > 0 {
			hints = append(hints, fmt.Sprintf("%d %s", n, kind.plural))
		}
	}
	if mine > 0 {
		hints = append(hints, fmt.Sprintf("%d by you", mine))
	}
	return map[string]any{"userId": actor, "stats": map[string]any{"totalContributions": len(items), "byType": counts, "totalTextPieces": len(texts)},
		"hint": cmp.Or(strings.Join(hints, ", "), "no contributions found"), "allTexts": texts[:min(50, len(texts))], "contributions": rows}
}
