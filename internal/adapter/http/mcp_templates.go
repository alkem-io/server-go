package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

var mcpTemplateKinds = map[string]string{
	"space": "space", "post": "callout", "document": "whiteboard", "response_default": "post",
	"guidelines": "community-guidelines", "classification": "classification",
}

// templatesLimit is navigate_templates' list and search maximum (#237): a larger limit answers that many.
const templatesLimit = 500

type templateNavigation struct {
	Action, TemplateType, SearchQuery, OutputMode string
	TemplateID, InnovationPackID                  *uuid.UUID
	Limit                                         int64
}

func callNavigateTemplates(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	input := templateNavigation{OutputMode: "summary", Limit: 20}
	if _, err := app.DecodeStrictJSON(arguments, &input, "action", "templateType", "searchQuery", "outputMode", "templateId", "innovationPackId", "limit"); err != nil ||
		!slices.Contains([]string{"list", "search", "details"}, input.Action) || !slices.Contains([]string{"summary", "detailed", "semantic"}, input.OutputMode) ||
		input.Action == "details" && input.TemplateID == nil || input.Limit < 1 {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if input.TemplateType != "" && !slices.Contains(slices.Collect(maps.Values(mcpTemplateKinds)), input.TemplateType) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if input.Action == "search" {
		return input.search(w, ctx, svc)
	}
	var result any
	err := svc.Boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		var err error
		result, err = input.read(ctx, svc)
		return err
	})
	if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
		return mcpToolFailure(w, "FORBIDDEN", mcpReadTarget)
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	return mcpJSONResult(w, result, false, mcpReadRetry)
}

func (input templateNavigation) search(w http.ResponseWriter, ctx context.Context, svc app.MCPResourceService) *mcpResult {
	kinds := make([]string, 0, len(mcpTemplateKinds))
	for kind, wire := range mcpTemplateKinds {
		if input.TemplateType == "" || input.TemplateType == wire {
			kinds = append(kinds, kind)
		}
	}
	page, err := svc.Search.MCPTemplates(ctx, input.SearchQuery, input.InnovationPackID, kinds, int(min(input.Limit, templatesLimit)))
	if errors.Is(err, domain.ErrInvalid) {
		return mcpToolFailure(w, "VALIDATION", "Set query to the words you want to find.")
	}
	if errors.Is(err, domain.ErrNotFound) {
		return mcpToolFailure(w, "FORBIDDEN", mcpReadTarget)
	}
	if errors.Is(err, domain.ErrUnavailable) {
		return mcpToolFailure(w, "UNAVAILABLE", "Template search is not available yet. List templates or open one by ID.")
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	items := make([]mcpTemplateItem, 0, len(page.Hits))
	for _, hit := range page.Hits {
		item := mcpTemplateMetadata(page.Faces[hit.NodeID], mcpTemplateKinds[hit.Kind])
		pack := mcpTemplateMetadata(page.Faces[hit.PackID], "")
		item.Pack = &mcpTemplatePackRef{ID: pack.ID, Name: pack.Name}
		items = append(items, item)
	}
	result := map[string]any{"query": input.SearchQuery, "totalMatches": page.Total, "results": items}
	if input.TemplateType != "" {
		result["templateType"] = input.TemplateType
	}
	if input.OutputMode == "semantic" {
		result["interpretation"] = templateSearchHints(input.SearchQuery, items)
	}
	return mcpJSONResult(w, result, false, mcpReadRetry)
}

func templateSearchHints(query string, items []mcpTemplateItem) []string {
	if len(items) == 0 {
		return []string{fmt.Sprintf(`No templates found matching "%s"`, query), `Try a broader search term or browse all templates with action="list"`}
	}
	kinds := []string{}
	for _, item := range items {
		if !slices.Contains(kinds, item.Kind) {
			kinds = append(kinds, item.Kind)
		}
	}
	return []string{fmt.Sprintf(`Found %d templates matching "%s"`, len(items), query),
		"Template types: " + strings.Join(kinds, ", "), fmt.Sprintf("Best match: %s (%s)", items[0].Name, items[0].Kind)}
}

func (input templateNavigation) read(ctx context.Context, svc app.MCPResourceService) (any, error) {
	if input.Action == "details" {
		return readMCPTemplateDetails(ctx, svc, *input.TemplateID)
	}
	limit := int(min(input.Limit, templatesLimit))
	packs, err := readMCPTemplatePacks(ctx, svc, input.InnovationPackID, input.TemplateType, limit)
	if err != nil {
		return nil, err
	}
	return listMCPTemplates(packs, input.TemplateType, input.OutputMode, limit), nil
}

type mcpTemplatePackRef struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

type mcpTemplateItem struct {
	ID          uuid.UUID           `json:"id"`
	Handle      string              `json:"nameID"`
	Kind        string              `json:"type"`
	Name        string              `json:"displayName"`
	Description *string             `json:"description,omitempty"`
	Tags        []string            `json:"tags"`
	Pack        *mcpTemplatePackRef `json:"innovationPack,omitempty"`
}

type mcpTemplatePack struct {
	Ref         mcpTemplatePackRef
	Handle      string
	Description *string
	Items       []mcpTemplateItem
}

// readMCPTemplatePacks reads the listed packs in spans after the last pack read, one pack and then twice as many each
// round, until their readable templates of the kind fill the page or the packs end: a page reads its packs, not the whole
// catalogue (#237). Each pack is read whole, since the list shows every visited pack's template counts.
func readMCPTemplatePacks(ctx context.Context, svc app.MCPResourceService, packID *uuid.UUID, kind string, limit int) ([]mcpTemplatePack, error) {
	var packs []mcpTemplatePack
	var after *uuid.UUID
	for span, listed := 1, 0; ; span = min(2*span, math.MaxInt32) {
		candidates, err := svc.Templates.ListMCPTemplateCandidates(ctx, packID, slices.Collect(maps.Keys(mcpTemplateKinds)), after, int32(span)) // #nosec G115 -- span is at most math.MaxInt32.
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			break
		}
		faces, err := svc.Boot.MCPTemplateFaces(ctx, candidates)
		if err != nil {
			return nil, err
		}
		var read, found int
		packs, read, found = placeMCPTemplates(packs, candidates, faces, kind)
		if listed += found; packID != nil || listed >= limit || read < span {
			break
		}
		after = &candidates[len(candidates)-1].PackID
	}
	if packID != nil && len(packs) == 0 {
		return nil, domain.ErrNotFound
	}
	return packs, nil
}

// placeMCPTemplates appends a span's readable packs and templates in order, and counts the span's packs and its readable
// templates of the kind.
func placeMCPTemplates(packs []mcpTemplatePack, candidates []app.MCPTemplateCandidate, faces app.BootDocument, kind string) (placed []mcpTemplatePack, read, found int) {
	for i, row := range candidates {
		if i == 0 || candidates[i-1].PackID != row.PackID {
			read++
		}
		header := faces[row.PackID]
		if !header.Has("READ") {
			continue
		}
		if len(packs) == 0 || packs[len(packs)-1].Ref.ID != row.PackID {
			face := mcpTemplateMetadata(header, "")
			packs = append(packs, mcpTemplatePack{Ref: mcpTemplatePackRef{ID: header.ID, Name: face.Name}, Handle: face.Handle, Description: face.Description})
		}
		if template := faces[row.NodeID]; row.Kind != "" && template.Has("READ") {
			pack := &packs[len(packs)-1]
			item := mcpTemplateMetadata(template, mcpTemplateKinds[row.Kind])
			item.Pack = &pack.Ref
			pack.Items = append(pack.Items, item)
			if kind == "" || item.Kind == kind {
				found++
			}
		}
	}
	return packs, read, found
}

func mcpTemplateMetadata(h *app.NodeHeader, kind string) mcpTemplateItem {
	item := mcpTemplateItem{ID: h.ID, Kind: kind, Handle: *cmp.Or(h.Handle, new(string)), Tags: append([]string{}, h.Tags...)}
	item.Name = *cmp.Or(h.DisplayName, &item.Handle)
	item.Description = h.Description
	if h.Details.Meta != nil {
		item.Description = h.Details.Meta.Description
	}
	return item
}

func mcpTemplatePreview(text string, limit int) string {
	units := utf16.Encode([]rune(text))
	return string(utf16.Decode(units[:min(len(units), limit)]))
}

func listMCPTemplates(packs []mcpTemplatePack, kind, mode string, limit int) map[string]any {
	if len(packs) == 0 {
		return map[string]any{"message": "No accessible innovation packs found.", "hint": "Innovation packs contain reusable templates for spaces, callouts, and more."}
	}
	var packRows []map[string]any
	items := make([]mcpTemplateItem, 0, limit)
	counts := make(map[string]int)
	for _, pack := range packs {
		types := make(map[string]int)
		for _, item := range pack.Items {
			types[item.Kind]++
			if len(items) < limit && (kind == "" || item.Kind == kind) {
				items = append(items, item)
				counts[item.Kind]++
			}
		}
		row := map[string]any{"id": pack.Ref.ID, "name": pack.Ref.Name, "templates": len(pack.Items), "types": types}
		if mode == "detailed" {
			row = map[string]any{"id": pack.Ref.ID, "nameID": pack.Handle, "displayName": pack.Ref.Name, "templateCounts": types, "totalTemplates": len(pack.Items)}
			row["description"] = pack.Description
		}
		packRows = append(packRows, row)
		if len(items) == limit {
			break
		}
	}
	switch mode {
	case "detailed":
		for i, item := range items {
			if item.Description != nil {
				items[i].Description = new(mcpTemplatePreview(*item.Description, 200))
			}
		}
		return map[string]any{"totalTemplates": len(items), "innovationPacks": packRows, "templates": items}
	case "semantic":
		return semanticMCPTemplates(items, packRows, kind)
	default:
		filter := any("all")
		if kind != "" {
			filter = map[string]string{"type": kind}
		}
		compact := make([]map[string]any, 0, len(items))
		for _, item := range items {
			compact = append(compact, map[string]any{"id": item.ID, "name": item.Name, "type": item.Kind, "pack": item.Pack.Name})
		}
		return map[string]any{"filter": filter, "summary": map[string]any{"totalTemplates": len(items), "innovationPacks": len(packRows), "byType": counts}, "innovationPacks": packRows, "templates": compact}
	}
}

func semanticMCPTemplates(items []mcpTemplateItem, packs []map[string]any, kind string) map[string]any {
	byType := make(map[string][]map[string]any)
	tags := make([]string, 0, 10)
	for _, item := range items {
		byType[item.Kind] = append(byType[item.Kind], map[string]any{"id": item.ID, "name": item.Name, "tags": item.Tags})
		for _, tag := range item.Tags {
			if len(tags) < 10 && !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
	}
	hints := []string{fmt.Sprintf("Found %d templates across %d innovation packs", len(items), len(packs)), "Showing all template types"}
	if kind != "" {
		hints[1] = "Filtered to " + kind + " templates only"
	}
	if len(tags) > 0 {
		hints = append(hints, "Common tags: "+strings.Join(tags, ", "))
	}
	packLabels := make([]string, 0, len(packs))
	for _, pack := range packs {
		packLabels = append(packLabels, fmt.Sprintf("%s (%d)", pack["name"], pack["templates"]))
	}
	return map[string]any{"stats": map[string]any{"templates": len(items), "packs": len(packs), "filter": cmp.Or(kind, "all")}, "interpretation": hints, "byType": byType, "packs": packLabels}
}

var mcpTemplateUsage = map[string]string{
	"space":                "Use this template when creating a new space to get a pre-configured collaboration structure.",
	"callout":              "Apply this template to create a new callout for gathering contributions or discussions.",
	"whiteboard":           "Use this template to create a new whiteboard with pre-defined visual elements.",
	"post":                 "Apply this template when creating posts to get consistent formatting and structure.",
	"community-guidelines": "Use this template to set up community guidelines for your space.",
	"classification":       "Use this template to add a structured Classification (e.g. SDGs, Language, Sector) to a Space.",
}

func readMCPTemplateDetails(ctx context.Context, svc app.MCPResourceService, id uuid.UUID) (any, error) {
	node, headers, err := svc.Boot.Node(ctx, id, app.SpaceSelection{Parents: true,
		Fields:     []string{"id", "handle", "kind", "about", "displayName", "description", "tags", "body", "depth", "contentKind", "content", "docType", "contentFile"},
		PostFields: app.PostReadFields{Content: true}})
	if err != nil {
		return nil, err
	}
	if !node.Has("READ") || node.Type != "template" {
		return nil, domain.ErrNotFound
	}
	if node.Details.TemplateKind == nil {
		return nil, domain.ErrUnavailable
	}
	kind := mcpTemplateKinds[*node.Details.TemplateKind]
	var body *app.NodeHeader
	if node.Details.BodyID != nil {
		body = headers[*node.Details.BodyID]
	}
	content, err := mcpTemplateContent(ctx, svc, node.ID, kind, body)
	if err != nil {
		return nil, err
	}
	metadata := mcpTemplateMetadata(node, kind)
	if node.ParentID != nil {
		if pack := headers[*node.ParentID]; pack.FaceVisible() && pack.Type == "innovation_pack" {
			face := mcpTemplateMetadata(pack, "")
			metadata.Pack = &mcpTemplatePackRef{ID: pack.ID, Name: face.Name}
		}
	}
	return struct {
		mcpTemplateItem
		Content map[string]any `json:"content"`
		Usage   string         `json:"usage"`
	}{metadata, content, mcpTemplateUsage[kind]}, nil
}

func mcpTemplateContent(ctx context.Context, svc app.MCPResourceService, id uuid.UUID, kind string, body *app.NodeHeader) (map[string]any, error) {
	result := map[string]any{"type": kind}
	switch kind {
	case "post", "community-guidelines":
		section, err := svc.Templates.ReadMCPTemplateSection(ctx, id)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return nil, err
		}
		if kind == "community-guidelines" {
			result["hasGuidelines"] = len(section) > 0
			break
		}
		var description string
		if len(section) > 0 {
			if err := json.Unmarshal(section, &description); err != nil {
				return nil, err
			}
			result["defaultDescriptionPreview"] = mcpTemplatePreview(description, 100)
		}
		result["hasDefaultDescription"] = description != ""
	case "whiteboard":
		if !body.Has("READ") || body.Document == nil || body.Document.DocType != "excalidraw" {
			return nil, domain.ErrNotFound
		}
		result["hasContent"] = body.Document.ContentFile != nil
		result["applyHint"] = "To create a whiteboard from this template, call create_whiteboard (or create_whiteboard_in_space) with fromTemplateId set to this template id. Do not fetch or pass the scene yourself."
	case "callout":
		if body.Has("READ") {
			result["nameID"] = body.Handle
			// The native post stores its settings on the admitted body row.
			result["hasFraming"], result["hasSettings"] = body.Details.ContentKind != nil, true
		}
	case "space":
		if body.FaceVisible() {
			result["hasCollaboration"], result["level"] = true, body.Details.Depth
		}
	}
	return result, nil
}
