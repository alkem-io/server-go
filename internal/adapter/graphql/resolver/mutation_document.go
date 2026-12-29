package resolver

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) OpenDocument(ctx context.Context, id uuid.UUID) (*model.DocumentSession, error) {
	session, err := r.Svc.Document.Open(ctx, id)
	if err != nil {
		return nil, err
	}
	// editDeniedReason stays null: legacy computed the read-only reason in the client, from privileges it already reads
	// (client-web whiteboardFooterMapper.ts getReadonlyReason); the server derives none.
	return &model.DocumentSession{Kind: model.DocumentSessionKind(session.Kind), EditorURL: session.EditorURL, Token: session.Token,
		ExpiresAt: session.ExpiresAt}, nil
}

func (r *documentResolver) SaveServiceAvailable(ctx context.Context, obj *model.Document) (*bool, error) {
	return r.Svc.Document.SaveServiceAvailable(ctx, app.DocumentSessionState{
		ID: obj.ID, Engine: obj.Engine, Readable: obj.Can != nil && obj.Can.Read,
	})
}

func (r *mutationResolver) UpdateDocument(ctx context.Context, id uuid.UUID, about *model.UpdateAboutInput, updatePolicy *model.UpdatePolicy, settings any) (*model.Document, error) {
	in := app.UpdateDocumentInput{ID: id}
	var err error
	if in.Profile, err = profilePatch(about); err != nil {
		return nil, err
	}
	if in.Facets, err = aboutFacets(about); err != nil {
		return nil, err
	}
	preview, err := documentSettings(settings)
	if err != nil {
		return nil, err
	}
	previewSeen := len(preview) != 0
	for _, facet := range in.Facets {
		if facet.Namespace == "core" && facet.Name == "preview_settings" {
			if previewSeen {
				return nil, &app.ValidationError{Message: "core.preview_settings may be supplied only once", Cause: domain.ErrInvalid}
			}
			previewSeen = true
		}
	}
	in.Facets = append(in.Facets, preview...)
	if updatePolicy != nil {
		policy := strings.ToLower(string(*updatePolicy))
		in.UpdatePolicy = &policy
	}
	if err := r.Svc.Document.Update(ctx, in); err != nil {
		return nil, err
	}
	return r.rereadDocument(ctx, id)
}

// rereadDocument answers a written document through the one node read, its face read whatever the response selects (a
// document's node answers only with its face, as blueprintResult's faceFields).
func (r *mutationResolver) rereadDocument(ctx context.Context, id uuid.UUID) (*model.Document, error) {
	operation, selections := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	selection := nodeSelection(operation, selections)
	selection.Fields = append(selection.Fields, "docType")
	n, headers, err := r.Svc.Boot.Node(ctx, id, selection)
	if err == nil && n == nil {
		err = domain.ErrNotFound
	}
	if err == nil {
		err = checkFace(operation, []ast.SelectionSet{selections}, n)
	}
	if err != nil {
		return nil, err
	}
	return bootDocument(n, headers)
}

func (r *mutationResolver) DeleteDocument(ctx context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	parent, err := r.Svc.Document.Delete(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.deleteResult(ctx, id, parent)
}

func (r *mutationResolver) CreateDocument(ctx context.Context, input model.CreateDocumentInput) (*model.BlueprintResult, error) {
	in := app.CreateDocumentInput{Parent: input.Parent, DisplayName: input.DisplayName, Handle: input.Handle,
		DocType: strings.ToLower(string(input.DocType)), Role: "standalone", Draft: input.Draft != nil && *input.Draft,
		Source: input.SourceDocument, File: input.File, InitialMarkdown: input.InitialMarkdown}
	if input.Role != nil {
		in.Role = strings.ToLower(string(*input.Role))
	}
	if input.DraftPurpose != nil {
		in.DraftPurpose = strings.ToLower(string(*input.DraftPurpose))
	}
	if input.Blueprint != nil {
		blueprint, err := json.Marshal(input.Blueprint)
		if err != nil {
			return nil, domain.ErrInvalid
		}
		in.Blueprint = blueprint
	}
	id, err := r.Svc.Document.Create(ctx, in)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, &app.CopyResult{Root: id}, "docType")
}

// documentSettings maps updateDocument's settings to the one document setting, previewSettings, the core.preview_settings
// attribute it projects (never a second settings JSON path), written as an
// About facet is.
func documentSettings(settings any) ([]app.AttributeInput, error) {
	if settings == nil {
		return nil, nil
	}
	fields, ok := settings.(map[string]any)
	if !ok {
		return nil, &app.ValidationError{Message: "settings: an object", Cause: domain.ErrInvalid}
	}
	inputs := make([]app.AttributeInput, 0, len(fields))
	for key, value := range fields {
		if key != "previewSettings" {
			return nil, &app.ValidationError{Message: "settings." + key + ": not a document setting (previewSettings is)", Cause: domain.ErrInvalid}
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, domain.ErrInvalid
		}
		inputs = append(inputs, app.AttributeInput{Namespace: "core", Name: "preview_settings", Value: raw})
	}
	return inputs, nil
}

func (r *mutationResolver) ReplaceDocument(ctx context.Context, id, sourceDocument uuid.UUID) (*model.Document, error) {
	if err := r.Svc.Document.Replace(ctx, id, sourceDocument); err != nil {
		return nil, err
	}
	return r.rereadDocument(ctx, id)
}
