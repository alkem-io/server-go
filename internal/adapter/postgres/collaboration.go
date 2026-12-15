package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/domain/entity"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type CollaborationDocument struct {
	Type                 string
	Version              int64
	Content, Preview     *uuid.UUID
	Bucket               uuid.UUID
	CreatedAt, UpdatedAt time.Time
	MultiUser            bool
	PreviewMode          string
	PreviewCrop          *struct{ X, Y, Width, Height float64 }
}

// previewSettings reads a stored core.preview_settings value; a document without one is auto.
func previewSettings(stored []byte) (app.PreviewSettings, error) {
	settings := app.PreviewSettings{Mode: "auto"}
	if stored == nil {
		return settings, nil
	}
	err := json.Unmarshal(stored, &settings)
	return settings, err
}

func (s *Store) MissingCollaborationPreviews(ctx context.Context) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		return bound.q.MissingCollaborationPreviews(ctx)
	})
}

func (s *Store) DeferCollaborationPreview(ctx context.Context, id uuid.UUID, version int64, observedAt, retryAt time.Time) error {
	args := sqlc.DeferCollaborationPreviewParams{ID: id, Version: version, ObservedAt: observedAt}
	if !retryAt.IsZero() {
		args.RetryAt = &retryAt
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.DeferCollaborationPreview(ctx, args)
	})
}

func (s *Store) CollaborationDocument(ctx context.Context, id uuid.UUID) (CollaborationDocument, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (CollaborationDocument, error) {
		row, err := bound.q.CollaborationDocument(ctx, id)
		if err != nil {
			return CollaborationDocument{}, mapErr(err)
		}
		settings, err := previewSettings(row.PreviewSettings)
		return CollaborationDocument{
			Type: row.DocType, Version: row.ContentVersion, Content: row.ContentFileID, Preview: row.PreviewFileID,
			Bucket: row.Bucket, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, MultiUser: row.MultiUser,
			PreviewMode: settings.Mode, PreviewCrop: settings.Coordinates,
		}, err
	})
}

// SaveCollaborationDocument records a saved version and, in the same transaction, the activity of each editor
// connection it contains: the parent post's route whose aggregate is this document (none for another slot's board),
// attributed to that editor.
func (s *Store) SaveCollaborationDocument(ctx context.Context, id uuid.UUID, version int64, editors []uuid.UUID) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		parent, err := bound.q.SaveCollaborationDocument(ctx, sqlc.SaveCollaborationDocumentParams{ID: id, Version: version})
		if err != nil {
			return err
		}
		tx := &transaction{BoundStore: bound}
		if err := app.EntityChanged(ctx, tx, id); err != nil || len(editors) == 0 {
			return err
		}
		routes, err := tx.ProducerEvents(ctx, "whiteboardContentModified", parent)
		if err != nil {
			return err
		}
		var events []kind.OutboxEvent
		for _, route := range slices.DeleteFunc(routes, func(e kind.OutboxEvent) bool { return e.AggregateID != id }) {
			for _, editor := range editors {
				event, err := editorEvent(route, editor)
				if err != nil {
					return err
				}
				events = append(events, event)
			}
		}
		return tx.Enqueue(ctx, events)
	})
}

// editorEvent attributes a route event to its editor, who is not the transaction's actor (one per transaction).
func editorEvent(route kind.OutboxEvent, editor uuid.UUID) (kind.OutboxEvent, error) {
	var payload map[string]any
	err := json.Unmarshal(route.Payload, &payload)
	if err != nil {
		return route, err
	}
	payload["attribution"] = map[string]uuid.UUID{"effective": editor}
	payload["refs"] = map[string][]uuid.UUID{"actors": {editor}, "subjects": {route.AggregateID}}
	route.Payload, err = json.Marshal(payload)
	return route, err
}

func (s *Store) AttachCollaborationContent(ctx context.Context, id, file uuid.UUID) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		_, err := bound.q.AttachDocumentContent(ctx, sqlc.AttachDocumentContentParams{ID: id, File: file})
		return err
	})
}

func (s *Store) AttachCollaborationPreview(ctx context.Context, id, file, content uuid.UUID, version int64, hash [32]byte) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		updated, err := bound.q.SetCollaborationPreview(ctx, sqlc.SetCollaborationPreviewParams{
			ID: id, File: file, Source: content, Version: version, SourceHash: hash[:],
		})
		if err != nil {
			return err
		}
		if updated == 0 {
			return domain.ErrConflict
		}
		return ownFiles(ctx, bound.q, sqlc.ReferenceAdmittedFilesParams{
			Owner: id, Files: []uuid.UUID{file},
		})
	})
}

func (s *Store) RetireCollaborationFiles(ctx context.Context, id uuid.UUID, assets []uuid.UUID) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		about, err := bound.ownerTextFiles(ctx, id)
		if err != nil {
			return err
		}
		files, err := bound.q.CollaborationReferencedFiles(ctx, id)
		if err != nil || len(files) == 0 {
			return err
		}
		named, err := bound.q.OwnerNamedFileUses(ctx, sqlc.OwnerNamedFileUsesParams{Owner: id, Files: files})
		if err != nil {
			return err
		}
		return bound.RetireUnreferencedItemFiles(ctx, id, append(append(about, named...), assets...))
	})
}

func (s *Store) RecordCollaborationContribution(ctx context.Context, id uuid.UUID, actors []uuid.UUID) error {
	event, err := app.DocumentWindowEvent(id, true, actors, nil)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{event})
	})
}

func (s *Store) CollaborationFileIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		files, err := bound.q.CollaborationReferencedFiles(ctx, id)
		return files, mapErr(err)
	})
}

// PlaceCollaborationFiles uses the same content admission as the other save paths.
func (s *Store) PlaceCollaborationFiles(ctx context.Context, request app.CollaborationFilePlacement) (map[uuid.UUID]uuid.UUID, error) {
	if request.Actor == uuid.Nil || request.Actor == entity.AnonymousActorID || request.Document == uuid.Nil {
		return nil, domain.ErrForbidden
	}
	ctx = app.WithActor(ctx, app.ActorContext{Requester: request.Actor, Effective: request.Actor})
	var files map[uuid.UUID]uuid.UUID
	err := writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) (err error) {
		allowed, err := bound.Credentials().HasPrivilege(ctx, request.Actor, request.Document, "UPDATE_CONTENT")
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		files, err = bound.copyTextFiles(ctx, request.Document, request.Files)
		return err
	})
	return files, err
}

// CollaborativeFileOwner returns the document holding a mutable Yjs checkpoint.
func (s *Store) CollaborativeFileOwner(ctx context.Context, file uuid.UUID) (uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) (uuid.UUID, error) {
		owner, err := b.q.CollaborativeFileOwner(ctx, file)
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil
		}
		return owner, err
	})
}
