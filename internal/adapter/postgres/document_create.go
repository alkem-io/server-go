package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type documentCreationRepository struct{ t *transaction }

func (t *transaction) DocumentCreation() app.DocumentCreationRepository {
	return &documentCreationRepository{t: t}
}

func (r *documentCreationRepository) AfterCommit(run func(context.Context)) {
	r.t.db.AfterCommit(run)
}

func (r *documentCreationRepository) State(ctx context.Context, _, parent uuid.UUID, docType, role string) (app.DocumentCreationState, error) {
	row, err := r.t.q.DocumentCreationState(ctx, sqlc.DocumentCreationStateParams{Parent: parent, DocType: sqlc.AuthzEntityKind(docType), Role: sqlc.AuthzCreationContext(role)})
	if err != nil {
		return app.DocumentCreationState{}, mapErr(err)
	}
	post := app.PostDocumentPolicy{Space: row.PostSpace, ContentKind: string(row.PostContentKind.AuthzEntityKind),
		ResponseKind: string(row.PostResponseKind.AuthzEntityKind), SlotOccupied: row.PostSlotOccupied}
	if row.PostResponseDocumentTypes != nil {
		if err := json.Unmarshal(row.PostResponseDocumentTypes, &post.ResponseDocumentTypes); err != nil {
			return app.DocumentCreationState{}, fmt.Errorf("post response document types: %w", err)
		}
	}
	return app.DocumentCreationState{VerifiedOperation: app.VerifiedOperation{Operation: string(row.Operation), Resource: row.Resource}, ParentType: string(row.EntityType), Engine: row.Engine, Readable: row.Readable, Writable: row.Writable, Entitled: row.Entitled,
		Bucket: row.Bucket, Post: post}, nil
}

func (r *documentCreationRepository) Source(ctx context.Context, id uuid.UUID) (app.DocumentSource, error) {
	row, err := r.t.q.DocumentCopySource(ctx, id)
	source := app.DocumentSource{Readable: row.Readable, DocType: string(row.DocType), Engine: row.Engine, Name: row.DisplayName, Content: row.ContentFileID}
	if row.Size != nil {
		source.Snapshot = app.DocumentContentFile{ID: *row.ContentFileID, Hash: row.ContentHash, Size: *row.Size, MIME: *row.Mime, Name: *row.Name}
	}
	return source, mapErr(err)
}

func (r *documentCreationRepository) PostCopySnapshots(ctx context.Context, sources []uuid.UUID, destination uuid.UUID, documentKind *string) ([]app.PostCopySnapshot, error) {
	params := sqlc.PostCopySnapshotsParams{Sources: sources, Destination: destination}
	if documentKind != nil {
		params.DocumentKind = sqlc.NullAuthzEntityKind{AuthzEntityKind: sqlc.AuthzEntityKind(*documentKind), Valid: true}
	}
	rows, err := r.t.q.PostCopySnapshots(ctx, params)
	if err != nil {
		return nil, mapErr(err)
	}
	snapshots := make([]app.PostCopySnapshot, 0, len(rows))
	for _, row := range rows {
		admitted, err := copyableDocumentSlot(row.Role, row.DocType, row.ResponseKind, row.ResponsePolicy)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		snapshots = append(snapshots, app.PostCopySnapshot{Document: row.ID, Bucket: row.Bucket, DocType: row.DocType, Readable: row.Readable,
			File: app.DocumentContentFile{ID: row.FileID, Hash: row.ContentHash, Size: row.Size, MIME: row.Mime, Name: row.Name}})
	}
	return snapshots, nil
}

// CaptureDocumentSlots observes the slots of a capture's posts with their pinned content and bound assets.
func (r *documentCreationRepository) CaptureDocumentSlots(ctx context.Context, posts []uuid.UUID) ([]app.CapturedSlot, error) {
	rows, err := r.t.q.CaptureDocumentSlots(ctx, posts)
	if err != nil {
		return nil, mapErr(err)
	}
	var slots []app.CapturedSlot
	for _, row := range rows {
		if len(slots) == 0 || slots[len(slots)-1].Document != row.ID {
			admitted, err := copyableDocumentSlot(row.Role, row.DocType, row.ResponseKind, row.ResponsePolicy)
			if err != nil {
				return nil, err
			}
			if !admitted {
				continue
			}
			slot := app.CapturedSlot{Post: row.Post, Document: row.ID, DocType: row.DocType, ContentVersion: row.ContentVersion, Yjs: row.Yjs, Readable: row.Readable,
				File: row.FileID, Hash: row.ContentHash, Title: row.Title}
			if row.FileID != nil {
				slot.Size, slot.MIME, slot.Name = *row.Size, *row.Mime, *row.Name
			}
			slots = append(slots, slot)
		}
		if row.Asset != nil {
			slot := &slots[len(slots)-1]
			slot.Assets = append(slot.Assets, app.CapturedAsset{ID: *row.Asset, Hash: row.AssetHash, Size: *row.AssetSize, Readable: row.AssetReadable})
		}
	}
	return slots, nil
}

// Stage only the slots the copied post can use, before reading or copying their files.
func copyableDocumentSlot(role, docType, responseKind string, raw json.RawMessage) (bool, error) {
	if role != string(app.PostDocumentResponseDefault) {
		return true, nil
	}
	policy := app.PostDocumentPolicy{ResponseKind: responseKind}
	if err := json.Unmarshal(raw, &policy); err != nil {
		return false, err
	}
	return policy.AdmitsResponseDefault(docType), nil
}

func (r *documentCreationRepository) ContentFile(ctx context.Context, parent, file uuid.UUID) (app.DocumentContentFile, error) {
	row, err := r.t.q.DocumentContentFile(ctx, sqlc.DocumentContentFileParams{Parent: parent, File: file})
	return app.DocumentContentFile{MIME: row.Mime, Name: row.Name, OwnUpload: row.OwnUpload}, mapErr(err)
}

func (r *documentCreationRepository) ValidateBlueprint(ctx context.Context, raw json.RawMessage) error {
	descriptor := append([]byte(`{"kind":"document","body":`), raw...)
	descriptor = append(descriptor, '}')
	err := r.t.q.ValidateDocumentBlueprint(ctx, descriptor)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "AKB01" {
		return &app.ValidationError{Message: "blueprint: " + pgErr.Message, Cause: domain.ErrInvalid}
	}
	return mapErr(err)
}
