package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/internal/logging"
)

// ErrSavedContent means a known document's checkpoint is unavailable or cannot
// be projected. It is not an unknown document or a successfully empty result.
const ErrSavedContent = logging.Diagnostic("saved content cannot be read")

type savedProjection struct {
	metadata    port.MetadataStore
	checkpoints persistence.CheckpointStore
	maxBytes    int
}

// open returns a caller-owned scratch document, never a live room document.
func (s savedProjection) open(ctx context.Context, id model.DocumentID, kind model.ContentType) (*ycrdt.Doc, error) {
	_, update, err := s.load(ctx, id, kind)
	if err != nil {
		return nil, err
	}
	return decodeProjection(ctx, id, update)
}

func (s savedProjection) load(ctx context.Context, id model.DocumentID, kind model.ContentType) (model.Metadata, []byte, error) {
	if err := ctx.Err(); err != nil {
		return model.Metadata{}, nil, err
	}
	meta, err := s.metadata.Load(ctx, id)
	if err != nil {
		return model.Metadata{}, nil, err
	}
	if kind != "" && meta.ContentType != kind {
		return model.Metadata{}, nil, model.ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return model.Metadata{}, nil, err
	}
	snapshot, err := s.checkpoints.LoadCheckpoint(ctx, backend.DocumentID(id))
	if errors.Is(err, persistence.ErrNotFound) || errors.Is(err, persistence.ErrCorrupt) {
		return model.Metadata{}, nil, fmt.Errorf("%w: %w", ErrSavedContent, err)
	}
	if err != nil {
		return model.Metadata{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		return model.Metadata{}, nil, err
	}
	if !withinDocBytes(len(snapshot.Update), s.maxBytes) {
		return model.Metadata{}, nil, logging.Diagnostic("saved checkpoint exceeded byte limit").Annotate(ErrSavedContent)
	}
	if snapshot.Encoding != persistence.EncodingV2 || len(snapshot.Update) == 0 {
		return model.Metadata{}, nil, logging.Diagnostic("saved checkpoint has no V2 update").Annotate(ErrSavedContent)
	}
	return meta, snapshot.Update, nil
}

// withinDocBytes applies MAX_DOC_BYTES as the room does: zero disables it.
func withinDocBytes(n, limit int) bool { return limit <= 0 || n <= limit }

func decodeProjection(ctx context.Context, id model.DocumentID, update []byte) (*ycrdt.Doc, error) {
	doc := ycrdt.NewDoc(string(id))
	if len(update) > 0 {
		if err := ycrdt.ApplyUpdateV2(doc, update, nil); err != nil {
			doc.Destroy()
			return nil, logging.Diagnostic("apply saved V2 update").Annotate(fmt.Errorf("%w: %w", ErrSavedContent, err))
		}
	}
	if err := ctx.Err(); err != nil {
		doc.Destroy()
		return nil, err
	}
	return doc, nil
}

// current is a document's content as its editors see it: an open room's state, else the saved checkpoint. It never opens a room,
// whose lifecycle (save loop, eviction) a read would start for nothing.
func (m *Manager) current(ctx context.Context, id model.DocumentID, kind model.ContentType) (model.Metadata, []byte, error) {
	saved := savedProjection{metadata: m.deps.Metadata, checkpoints: m.deps.PreviewCheckpoint, maxBytes: m.cfg.Limits.MaxDocBytes}
	m.mu.Lock()
	room := m.rooms[id]
	m.mu.Unlock()
	if room != nil {
		if update, outcome := room.whiteboardSnapshot(ctx); outcome == "" {
			meta, err := saved.metadata.Load(ctx, id)
			if err == nil && meta.ContentType != kind {
				err = model.ErrNotFound
			}
			return meta, update, err
		}
	}
	meta, update, err := saved.load(ctx, id, kind)
	if errors.Is(err, persistence.ErrNotFound) {
		// Never saved (no content pointer): its content is empty, as a fresh room gives. A pointer without its checkpoint stays an error.
		if meta, loadErr := saved.metadata.Load(ctx, id); loadErr == nil && meta.ContentPointer == "" {
			return meta, nil, nil
		}
	}
	return meta, update, err
}
