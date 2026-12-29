package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *mutationResolver) RequestUpload(ctx context.Context, owner uuid.UUID, mime string, size int64, action string, destination, displayName *string, sortOrder *int, alt *string, aspectRatio *float64, onBehalfOf *uuid.UUID) (*model.UploadToken, error) {
	input := app.UploadRequest{Owner: owner, MIME: mime, Size: size, Action: app.UploadAction(action), OnBehalfOf: onBehalfOf}
	if input.Action == app.UploadReplaceContent {
		input.DisplayName, displayName = displayName, nil
	}
	if destination != nil || displayName != nil || sortOrder != nil || alt != nil || aspectRatio != nil {
		input.Destination = &app.UploadDestination{SortOrder: sortOrder, Alt: alt, AspectRatio: aspectRatio}
		if destination != nil {
			input.Destination.Slot = *destination
		}
		if displayName != nil {
			input.Destination.DisplayName = *displayName
		}
	}
	result, err := r.Svc.Upload.Request(ctx, input)
	if err != nil {
		return nil, err
	}
	return &model.UploadToken{Token: result.Token, URL: result.URL, ExpiresAt: result.ExpiresAt, MaxSize: int(result.MaxSize), AllowedMime: result.AllowedMIME}, nil
}

// DeleteFile deletes the file and answers the item it was listed under as the selected parent Node, null when the caller
// cannot read that item.
func (r *mutationResolver) DeleteFile(ctx context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	deletion, err := r.Svc.FileDelete.Delete(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.deleteResult(ctx, deletion.File, deletion.Parent)
}

// deleteResult answers a deletion's DeleteResult: the parent is read exactly as node(id) would for its selection.
func (r *mutationResolver) deleteResult(ctx context.Context, deleted, parent uuid.UUID) (*model.DeleteResult, error) {
	result := &model.DeleteResult{DeletedID: deleted}
	operation := graphql.GetOperationContext(ctx)
	for _, field := range graphql.CollectFields(operation, graphql.GetFieldContext(ctx).Field.Selections, nil) {
		if field.Name != "parent" {
			continue
		}
		// The deletion has committed: a failed parent lookup fails that field only, never the answered deletedId.
		n, headers, err := r.Svc.Boot.Node(ctx, parent, nodeSelection(operation, field.Selections))
		if err == nil {
			result.Parent, err = boundedNode(operation, n, headers, field.Selections)
		}
		if err != nil {
			graphql.AddError(graphql.WithPathContext(ctx, graphql.NewPathWithField(field.Alias)), err)
		}
	}
	return result, nil
}

// AttachFile attaches the file and answers its owner as node(id) would.
func (r *mutationResolver) AttachFile(ctx context.Context, owner uuid.UUID, file uuid.UUID, destination string, displayName string, sortOrder *int, alt *string, aspectRatio *float64) (model.Node, error) {
	if _, err := r.Svc.FileAttach.Attach(ctx, app.FileAttachment{Owner: owner, File: file, Destination: destination, DisplayName: displayName,
		SortOrder: sortOrder, Alt: alt, AspectRatio: aspectRatio}); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

func (r *mutationResolver) AttachInlineImage(ctx context.Context, owner, file uuid.UUID) (uuid.UUID, error) {
	return r.Svc.FileAttach.Attach(ctx, app.FileAttachment{Owner: owner, File: file, Destination: "inline"})
}

// DetachFile detaches the file and answers its owner as node(id) would.
func (r *mutationResolver) DetachFile(ctx context.Context, owner uuid.UUID, file uuid.UUID, destination string) (model.Node, error) {
	if err := r.Svc.FileAttach.Detach(ctx, owner, file, destination); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

// Files is the Storage tab's page; a listed file's folder and uploader are read as faces in one batch, each under its own
// verdict (a folder the caller cannot see at its face tier is null).
func (r *queryResolver) Files(ctx context.Context, resource uuid.UUID, includeSubspaces *bool, first *int, after *string) (*model.FileConnection, error) {
	var page *app.StoragePage
	var faces app.BootDocument
	err := r.Svc.Boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		var err error
		page, err = r.Svc.FileStorage.Files(ctx, resource, includeSubspaces != nil && *includeSubspaces, firstOr(first), after)
		if err != nil {
			return err
		}
		files := childSelections(ctx, childSelections(ctx, []ast.SelectionSet{graphql.GetFieldContext(ctx).Field.Selections}, "edges"), "node")
		folders, uploaders := childSelections(ctx, files, "folder"), childSelections(ctx, files, "uploadedBy")
		var actors, items []uuid.UUID
		for _, file := range page.Files {
			if file.Folder != nil && len(folders) > 0 {
				items = append(items, *file.Folder)
			}
			if file.UploadedBy != nil && len(uploaders) > 0 {
				actors = append(actors, *file.UploadedBy)
			}
		}
		operation := graphql.GetOperationContext(ctx)
		faces, err = r.Svc.Boot.Faces(ctx, actors, items, app.MergeSelections(nodeSelection(operation, folders...), nodeSelection(operation, uploaders...)))
		return err
	})
	if err != nil {
		return nil, err
	}
	total := page.Total
	result := &model.FileConnection{Edges: []model.FileEdge{}, TotalCount: &total,
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for _, file := range page.Files {
		node := FileModel(file.ID, file.Mime, file.Size)
		node.Name = file.Name
		node.CreatedAt = &file.CreatedAt
		node.UploadedBy = requestActor(file.UploadedBy, faces)
		node.Can = &model.FileCan{Delete: file.CanDelete}
		if file.Folder != nil {
			if node.Folder, err = bootNode(faces[*file.Folder], faces); err != nil {
				return nil, err
			}
		}
		result.Edges = append(result.Edges, model.FileEdge{Node: node, Cursor: file.Cursor})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}

func FileModel(id uuid.UUID, mime string, size int64) *model.File {
	return &model.File{ID: id, URL: "/api/files/" + id.String(), Mime: mime, Size: size}
}
