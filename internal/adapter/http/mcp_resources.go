package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type mcpResource struct {
	URI      string `json:"uri"`
	Name     string `json:"name"`
	MIMEType string `json:"mimeType"`
	read     func(context.Context, app.MCPResourceService, uuid.UUID) (any, error)
}

var mcpResources = []mcpResource{
	{"alkemio://spaces/{spaceId}", "Space", "application/json", readMCPSpace},
	{"alkemio://callouts/{calloutId}", "Callout", "application/json", readMCPCallout},
	{"alkemio://whiteboards/{whiteboardId}", "Whiteboard", "application/json", readMCPWhiteboard},
	{"alkemio://assistant/budget", "Assistant budget", "application/json", readMCPAssistantBudget},
}

func registerMCPResources(server *mcp.Server, svc app.MCPResourceService) {
	for _, resource := range mcpResources {
		prefix, _, addressed := strings.Cut(resource.URI, "{")
		read := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			w := ctx.Value(mcpExchangeKey{}).(*mcpAuthResponse).ResponseWriter
			uri := req.Params.URI
			id, _ := uuid.Parse(strings.TrimPrefix(uri, prefix))
			if addressed && id == uuid.Nil {
				return nil, mcpWireError(w, -32602, "", mcpResourceAddress)
			}
			value, err := resource.read(ctx, svc, id)
			text, marshalErr := json.Marshal(value)
			if err != nil || marshalErr != nil {
				code := "UNAVAILABLE"
				if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrNotFound) {
					code = "FORBIDDEN"
				}
				message := mcpReadRetry
				if code == "FORBIDDEN" {
					message = mcpReadTarget
				}
				return nil, mcpWireError(w, -32002, code, message)
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: resource.MIMEType, Text: string(text)}}}, nil
		}
		server.AddResource(&mcp.Resource{URI: resource.URI, Name: resource.Name, MIMEType: resource.MIMEType}, read)
		if addressed {
			server.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: resource.URI, Name: resource.Name, MIMEType: resource.MIMEType}, read)
		}
	}
}

func readMCPSpace(ctx context.Context, svc app.MCPResourceService, id uuid.UUID) (any, error) {
	core := "core"
	space, _, err := svc.Boot.Node(ctx, id, app.SpaceSelection{
		Fields: []string{"id", "handle", "about", "displayName", "tagline", "description", "facets"},
		Facets: []app.FacetFilter{{Namespace: &core, Names: []string{"purpose"}}},
	})
	if err != nil {
		return nil, err
	}
	if !space.Has("READ") || space.Type != "space" {
		return nil, domain.ErrNotFound
	}
	children := make([]map[string]any, 0)
	for cursor := (*string)(nil); ; {
		page, err := svc.Boot.Reader.Page(ctx, app.SubtreeQuery{Root: id, List: &app.SpaceList{},
			Selection: app.SpaceSelection{Fields: []string{"id", "handle", "displayName"}}}, app.SubspacesLimit, app.SubspacesLimit, cursor)
		if err != nil {
			return nil, err
		}
		for _, row := range page.Rows {
			child := page.Headers[row.ID]
			children = append(children, map[string]any{"id": child.ID, "nameID": child.Handle,
				"uri": "alkemio://spaces/" + child.ID.String(), "about": map[string]any{"profile": map[string]any{"displayName": child.DisplayName}}})
		}
		if !page.HasNext {
			break
		}
		cursor = &page.Rows[len(page.Rows)-1].Cursor
	}
	purpose, _ := space.Details.Meta.Facet("core", "purpose").(map[string]any)
	return map[string]any{"id": id, "nameID": space.Handle, "level": space.Details.Depth, "visibility": space.Status,
		"about": map[string]any{"profile": map[string]any{"displayName": space.DisplayName, "tagline": space.Tagline, "description": space.Description},
			"why": purpose["why"], "who": purpose["who"]}, "subspaces": children, "subspaceCount": len(children), "collaboration": map[string]any{"id": id}}, nil
}

func readMCPCallout(ctx context.Context, svc app.MCPResourceService, id uuid.UUID) (any, error) {
	fields := []string{"id", "handle", "about", "author", "content", "responsePolicy", "responseDefaults", "commentsEnabled", "docType"}
	selection := app.PostReadFields{Content: true, Selected: fields, DocumentFields: []string{"docType"},
		HeaderSelection: &app.SpaceSelection{Fields: fields, Parents: true, ReferencePaths: []string{"author"}}}
	result, err := svc.Posts.Read(ctx, app.PostFilter{ID: &id, Order: "MANUAL"}, 1, nil, nil, selection)
	if err != nil {
		return nil, err
	}
	post, header := result.Posts[id], result.Headers[id]
	if !header.Has("READ") {
		return nil, domain.ErrNotFound
	}
	framing := mcpPostContent(header, result.Headers, true)
	framing["profile"] = map[string]any{"displayName": header.DisplayName, "description": header.Description}
	contributions := make([]map[string]any, 0)
	for cursor := (*string)(nil); ; {
		result, err := svc.Posts.Read(ctx, app.PostFilter{Parent: &id, Order: "MANUAL"}, 100, cursor, nil, selection)
		if err != nil {
			return nil, err
		}
		for _, child := range result.Page.Rows {
			header := result.Headers[child.ID]
			if !header.Has("READ") {
				continue
			}
			item := mcpPostContent(header, result.Headers, false)
			item["id"], item["createdBy"] = child.ID, header.Details.SelectedReferences["author"]
			contributions = append(contributions, item)
		}
		if !result.Page.HasNext {
			break
		}
		cursor = &result.Page.Cursors[len(result.Page.Cursors)-1]
	}
	allowed := make([]string, 0)
	responseKind := *cmp.Or(post.ResponseKind, new(string))
	if responseKind == "document" {
		types, _ := post.ResponsePolicy["allowed_document_types"].([]any)
		for _, value := range types {
			name, _ := value.(string)
			kind := cmp.Or(mcpDocumentKinds[name], "collabora_document")
			if !slices.Contains(allowed, kind) {
				allowed = append(allowed, kind)
			}
		}
	} else if kind := (map[string]string{"text": "post", "link": "link"})[responseKind]; kind != "" {
		allowed = append(allowed, kind)
	}
	return map[string]any{"id": id, "nameID": header.Handle, "framing": framing,
		"settings":             map[string]any{"visibility": post.Status, "contribution": map[string]any{"allowedTypes": allowed}, "framing": map[string]any{"commentsEnabled": post.CommentsEnabled}},
		"contributionDefaults": map[string]any{"postDescription": post.ResponseDefaults["description"]}, "contributions": contributions, "contributionCount": len(contributions)}, nil
}

var mcpDocumentKinds = map[string]string{"excalidraw": "whiteboard", "richtext": "memo"}
var mcpFramingKinds = map[string]string{"text": "none", "gallery": "media_gallery"}

func mcpPostContent(header *app.NodeHeader, headers app.BootDocument, framing bool) map[string]any {
	item := map[string]any{"type": header.Details.ContentKind}
	switch value := header.Details.Content.(type) {
	case app.ActorLink:
		item["type"], item["link"] = "link", map[string]any{"id": value.ID, "uri": value.URI}
	case app.PostContentDocument:
		if document := headers[uuid.UUID(value)]; document.Has("READ") && document.Document != nil {
			kind := cmp.Or(mcpDocumentKinds[document.Document.DocType], "collabora_document")
			content := map[string]any{"id": document.ID}
			if kind == "whiteboard" {
				content["uri"] = "alkemio://whiteboards/" + document.ID.String()
			}
			item["type"] = kind
			if !framing || kind == "whiteboard" {
				item[kind] = content
			}
		}
	default:
		if framing {
			item["type"] = cmp.Or(mcpFramingKinds[header.Post.ContentKind], header.Post.ContentKind)
		} else {
			item["type"], item["post"] = "post", map[string]any{"id": header.ID}
		}
	}
	return item
}

func readMCPAssistantBudget(ctx context.Context, svc app.MCPResourceService, _ uuid.UUID) (any, error) {
	viewer, err := svc.Viewer.Viewer(ctx, app.SpaceSelection{Account: true, Platform: true}, nil)
	if err != nil {
		return nil, err
	}
	var entitlements []struct {
		Name  string
		Limit *int32
	}
	if account := viewer.Account; account != nil && len(account.Entitlements) != 0 {
		if err := json.Unmarshal(account.Entitlements, &entitlements); err != nil {
			return nil, err
		}
	}
	var allowance *int32
	for _, entitlement := range entitlements {
		if entitlement.Name == "account-ai-assistant-tokens-month" {
			allowance = entitlement.Limit
			break
		}
	}
	return map[string]any{"accessEnabled": slices.Contains(viewer.PlatformPrivileges, "ACCESS_VIRTUAL_ASSISTANT"), "tokensPerMonth": allowance}, nil
}

func readMCPBoard(ctx context.Context, svc app.MCPResourceService, id uuid.UUID) (*app.NodeHeader, error) {
	board, _, err := svc.Boot.Node(ctx, id, app.SpaceSelection{Fields: []string{"id", "displayName", "description", "docType", "updatePolicy"}})
	if err != nil {
		return nil, err
	}
	if !board.Has("READ") || board.Document == nil || board.Document.DocType != "excalidraw" {
		return nil, domain.ErrNotFound
	}
	return board, nil
}

func readMCPWhiteboard(ctx context.Context, svc app.MCPResourceService, id uuid.UUID) (any, error) {
	board, err := readMCPBoard(ctx, svc, id)
	if err != nil {
		return nil, err
	}
	createdBy, preview, err := svc.Boards.ReadMCPBoardMetadata(ctx, id)
	if err != nil {
		return nil, err
	}
	scene, err := svc.Scenes.ReadWhiteboardScene(ctx, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "profile": map[string]any{"displayName": board.DisplayName, "description": board.Description},
		"content":             map[string]any{"type": "excalidraw", "elements": scene.Elements, "files": scene.Files},
		"contentUpdatePolicy": board.Document.UpdatePolicy, "createdBy": createdBy, "previewSettings": preview}, nil
}
