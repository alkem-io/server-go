package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	db "github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type Store struct {
	DB    *db.Store
	Actor uuid.UUID
}

func (s Store) system(ctx context.Context) context.Context {
	return app.WithActor(ctx, app.ActorContext{Requester: s.Actor, Effective: s.Actor})
}

func (s Store) MissingPreviews(ctx context.Context) ([]uuid.UUID, error) {
	return s.DB.MissingCollaborationPreviews(s.system(ctx))
}

func (s Store) Load(ctx context.Context, id model.DocumentID) (model.Metadata, error) {
	document, err := uuid.Parse(string(id))
	if err != nil {
		return model.Metadata{}, model.ErrNotFound
	}
	row, err := s.DB.CollaborationDocument(s.system(ctx), document)
	if errors.Is(err, domain.ErrNotFound) {
		return model.Metadata{}, model.ErrNotFound
	}
	if err != nil {
		return model.Metadata{}, err
	}
	content := model.ContentTypeMemo
	if row.Type == "excalidraw" {
		content = model.ContentTypeWhiteboard
	}
	meta := model.Metadata{
		ID: id, ContentType: content, Version: int(row.Version), Migrated: true, IsMultiUser: &row.MultiUser,
		StorageBucketID: row.Bucket, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		PreviewMode: row.PreviewMode, PreviewFileID: row.Preview,
	}
	if row.Content != nil {
		meta.ContentPointer = row.Content.String()
	}
	if row.PreviewCrop != nil {
		meta.PreviewCrop = *row.PreviewCrop
	}
	return meta, nil
}

func (s Store) Save(ctx context.Context, meta model.Metadata) error {
	document, err := uuid.Parse(string(meta.ID))
	if err != nil {
		return err
	}
	if meta.ContentPointer == "" {
		return s.DB.SaveCollaborationDocument(s.system(ctx), document, int64(meta.Version), meta.Editors)
	}
	file, err := uuid.Parse(meta.ContentPointer)
	if err != nil {
		return err
	}
	return s.DB.AttachCollaborationContent(s.system(ctx), document, file)
}

func (s Store) AttachPreview(ctx context.Context, id, file uuid.UUID, observed model.Metadata, hash [32]byte) error {
	content, err := uuid.Parse(observed.ContentPointer)
	if err != nil {
		return err
	}
	return s.DB.AttachCollaborationPreview(s.system(ctx), id, file, content, int64(observed.Version), hash)
}

func (s Store) RetireFiles(ctx context.Context, id uuid.UUID, files []uuid.UUID) error {
	return s.DB.RetireCollaborationFiles(s.system(ctx), id, files)
}

func (s Store) Contribution(ctx context.Context, id model.DocumentID, actors []uuid.UUID) error {
	document, err := uuid.Parse(string(id))
	if err != nil {
		return err
	}
	return s.DB.RecordCollaborationContribution(s.system(ctx), document, actors)
}

func (s Store) FileIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	return s.DB.CollaborationFileIDs(s.system(ctx), id)
}

func (s Store) DeferPreview(ctx context.Context, id uuid.UUID, observed model.Metadata, retryAt time.Time) error {
	return s.DB.DeferCollaborationPreview(s.system(ctx), id, int64(observed.Version), observed.UpdatedAt, retryAt)
}
