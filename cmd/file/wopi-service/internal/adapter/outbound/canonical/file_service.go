// Package canonical is the WOPI service's file adapter after the move into the file container: document metadata and bytes
// come from the canonical file rows and storage in the same binary instead of the legacy file-service over HTTP.
package canonical

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// FileService reads a WOPI file's metadata from its canonical row and its bytes through the file container's verified read.
type FileService struct {
	pool     *pgxpool.Pool
	download *app.FileDownloadService
	ingest   *app.FileIngestService
	system   uuid.UUID
	maxBytes int64
	OnSave   func(uuid.UUID)
}

func New(pool *pgxpool.Pool, download *app.FileDownloadService, ingest *app.FileIngestService, system uuid.UUID, maxBytes int64) *FileService {
	return &FileService{pool: pool, download: download, ingest: ingest, system: system, maxBytes: maxBytes}
}

func (s *FileService) FindByID(ctx context.Context, documentID string) (*model.Document, error) {
	id, err := uuid.Parse(documentID)
	if err != nil {
		return nil, nil //nolint:nilnil // the port answers nil for an unknown document
	}
	var (
		name, mime string
		size       int64
		createdBy  *uuid.UUID
		hash       []byte
		updated    time.Time
	)
	// UpdatedAt is the document's update time, which every save moves for CheckFileInfo. A file without a content
	// document retains its creation time.
	err = s.pool.QueryRow(ctx, `SELECT f.name,f.mime,f.size,f.created_by,f.content_hash,
 COALESCE((SELECT max(d.updated_at) FROM document d WHERE d.content_file_id=f.id),f.created_at)
 FROM file f WHERE f.id=$1`, id).Scan(&name, &mime, &size, &createdBy, &hash, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // the port answers nil for an unknown document
	}
	if err != nil {
		return nil, err
	}
	document := &model.Document{ID: documentID, ExternalID: hex.EncodeToString(hash), DisplayName: name, MimeType: mime, Size: size,
		AuthorizationPolicyID: documentID, UpdatedAt: updated}
	if createdBy != nil {
		document.CreatedBy = createdBy.String()
	}
	return document, nil
}

func (s *FileService) ReadFile(ctx context.Context, documentID string) (io.ReadCloser, error) {
	id, err := uuid.Parse(documentID)
	if err != nil {
		return nil, err
	}
	results := s.download.ReadContentBatch(s.asSystem(ctx), []uuid.UUID{id}, s.maxBytes)
	if len(results) != 1 {
		return nil, errors.New("file read answered no result")
	}
	if !results[0].Found {
		// The WOPI adapter classifies missing content separately from other read errors.
		if errors.Is(results[0].Err, domain.ErrNotFound) || errors.Is(results[0].Err, app.ErrBlobMissing) {
			return nil, fmt.Errorf("%w: %w", fs.ErrNotExist, results[0].Err)
		}
		return nil, results[0].Err
	}
	return io.NopCloser(bytes.NewReader(results[0].Content)), nil
}

// WriteFile replaces the document's content file in place through the file container's content replace (the imported
// store-and-link), as the system actor: the save re-check already asked core for the token's actor.
func (s *FileService) WriteFile(ctx context.Context, documentID string, content io.Reader) (*port.FileWriteResult, error) {
	id, err := uuid.Parse(documentID)
	if err != nil {
		return nil, err
	}
	var saver *uuid.UUID
	if actor, ok := port.SaverFrom(ctx); ok {
		if parsed, err := uuid.Parse(actor); err == nil {
			saver = &parsed
		}
	}
	stored, err := s.ingest.ReplaceContent(s.asSystem(ctx), id, saver, content)
	if err != nil {
		return nil, err
	}
	if s.OnSave != nil {
		s.OnSave(id)
	}
	return &port.FileWriteResult{ExternalID: hex.EncodeToString(stored.Hash[:]), MimeType: stored.MIME, Size: stored.Size}, nil
}

func (s *FileService) asSystem(ctx context.Context) context.Context {
	return app.WithActor(ctx, app.ActorContext{Requester: s.system, Effective: s.system})
}
