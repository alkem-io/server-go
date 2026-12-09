package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

func callCreateWhiteboard(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	var input struct {
		CalloutID      uuid.UUID
		DisplayName    string
		FromTemplateID *uuid.UUID
	}
	entry := ctx.Value(mcpAuditKey{}).(*audit.Write)
	entry.Outcome = "invalid"
	_, err := app.DecodeStrictJSON(arguments, &input, "calloutId", "displayName", "fromTemplateId")
	if err == nil && input.CalloutID != uuid.Nil {
		entry.SubjectID = &input.CalloutID
	}
	if entry.SubjectID == nil || strings.TrimSpace(input.DisplayName) == "" {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	return createMCPWhiteboard(w, ctx, svc, input.CalloutID, "post", "", input.DisplayName, input.FromTemplateID, nil)
}

func callCreateWhiteboardInSpace(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	var input struct {
		SpaceID, DisplayName string
		FromTemplateID       *uuid.UUID
	}
	ctx.Value(mcpAuditKey{}).(*audit.Write).Outcome = "invalid"
	if _, err := app.DecodeStrictJSON(arguments, &input, "spaceId", "displayName", "fromTemplateId"); err != nil {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if len(utf16.Encode([]rune(strings.TrimSpace(input.DisplayName)))) < 3 {
		return mcpToolFailure(w, "VALIDATION", "Enter a whiteboard name of at least three characters.")
	}
	parent, err := mcpWhiteboardSpace(ctx, svc.Boot, input.SpaceID)
	return createMCPWhiteboard(w, ctx, svc, parent, "space", input.SpaceID, input.DisplayName, input.FromTemplateID, err)
}

func createMCPWhiteboard(w http.ResponseWriter, ctx context.Context, svc app.MCPResourceService, parent uuid.UUID,
	parentType, spaceLocator, name string, template *uuid.UUID, err error) *mcpResult {
	entry := ctx.Value(mcpAuditKey{}).(*audit.Write)
	var result *app.CopyResult
	if err == nil {
		entry.SubjectID = &parent
		result, err = svc.Posts.CreateWhiteboardPost(ctx, parent, parentType, name, template, entry)
	}
	switch {
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrForbidden):
		entry.Outcome = audit.OutcomeRefused
		return mcpToolFailure(w, "FORBIDDEN", mcpWriteTarget)
	case errors.Is(err, domain.ErrInvalid):
		entry.Outcome = "invalid"
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	case err != nil:
		if entry.Outcome != audit.OutcomeCommitted {
			entry.Outcome = audit.OutcomeFailed
		}
		return mcpToolFailure(w, "UNAVAILABLE", mcpWriteRetry)
	}
	id := result.Documents[0].ID
	board := map[string]any{"id": id, "nameID": id, "displayName": name}
	// The board is committed. A browser link is available only through the ordinary face.
	if face, headers, err := svc.Boot.Node(ctx, id, app.SpaceSelection{Fields: []string{"url"}, Parents: true}); err == nil && face.FaceVisible() {
		if url := face.URL(headers); url != nil {
			board["url"] = strings.TrimRight(svc.PublicOrigin, "/") + *url
		}
	}
	reply := map[string]any{"created": true, "calloutId": result.Root, "whiteboard": board}
	if parentType == "space" {
		reply["spaceId"] = spaceLocator
	} else {
		reply["calloutId"], reply["contributionId"] = parent, result.Root
	}
	return mcpJSONResult(w, reply, false, mcpWriteRetry)
}

func mcpWhiteboardSpace(ctx context.Context, boot *app.BootService, value string) (uuid.UUID, error) {
	if id, err := uuid.Parse(value); err == nil {
		return id, nil
	}
	if value == "" || strings.ContainsAny(value, "/%?#") {
		return uuid.Nil, domain.ErrInvalid
	}
	space, err := boot.ResolveSpace(ctx, "/"+value, app.SpaceSelection{Fields: []string{"id"}})
	if err != nil {
		return uuid.Nil, err
	}
	if !space.Node.FaceVisible() || space.Node.Type != "space" {
		return uuid.Nil, domain.ErrNotFound
	}
	return space.Node.ID, nil
}
