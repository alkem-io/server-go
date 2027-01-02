package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
	"github.com/alkem-io/server-go/internal/logging"
)

// A candidate holds only a saved snapshot identity and its publication receipt.
type previewCandidate struct {
	id          model.DocumentID
	kind        model.ContentType
	fingerprint [sha256.Size]byte
	published   *atomic.Bool
	final       bool
	missing     bool
	live        *ycrdt.Doc // used synchronously by the closing room
	oversized   bool
}

func (c previewCandidate) wasPublished() bool {
	return c.published != nil && c.published.Load()
}

const previewSaveWindow = 5 * time.Second

// PreviewRecoveryInterval is both the recovery sweep interval and the minimum delay after a transient refusal.
const PreviewRecoveryInterval = 10 * time.Minute

func (r *Room) notePreviewSave(snapshot []byte) {
	if r.deps.offerPreview == nil {
		return
	}
	fingerprint := sha256.Sum256(snapshot)
	if r.savedPreview == fingerprint {
		return
	}
	r.savedPreview = fingerprint
	if r.previewTimer == nil {
		r.previewTimer = time.NewTimer(previewSaveWindow)
	}
}

func (r *Room) offerSavedPreview(final bool) {
	if r.deps.offerPreview == nil || r.savedPreview == ([sha256.Size]byte{}) || (r.savedPreview == r.initialPreview && (!final || r.deps.PreviewMetadata == nil)) {
		return
	}
	if r.previewOffer.published == nil || r.previewOffer.fingerprint != r.savedPreview {
		r.previewOffer = previewCandidate{
			id: r.id, kind: r.content, fingerprint: r.savedPreview, published: new(atomic.Bool),
		}
	}
	if !r.previewOffer.wasPublished() || (final && r.deps.PreviewMetadata != nil) {
		candidate := r.previewOffer
		candidate.final = final
		if final && r.deps.PreviewMetadata != nil {
			candidate.live = r.doc
			candidate.oversized = !withinDocBytes(r.docBytes, r.cfg.Limits.MaxDocBytes)
		}
		r.deps.offerPreview(candidate)
	}
}

func (c previewCandidate) documentUUID() (uuid.UUID, bool) {
	id, err := uuid.Parse(string(c.id))
	return id, err == nil && id != uuid.Nil && (c.missing || c.kind == model.ContentTypeMemo || c.kind == model.ContentTypeWhiteboard)
}

// previewWorker owns render goroutines and a FIFO of compact saved
// candidates; each goroutine draws a different document. Active rooms offer
// candidates without waiting. A closing room renders its final preview directly
// while it still owns the document.
type previewWorker struct {
	render func(context.Context, previewCandidate)
	ctx    context.Context //nolint:containedctx // The preview worker owns cancellable publication.
	stop   context.CancelFunc
	wake   chan struct{}
	done   sync.WaitGroup
	mu     sync.Mutex
	queue  []previewCandidate
	active map[model.DocumentID]previewCandidate // a document stays here until its draw exits
	cancel map[model.DocumentID]context.CancelFunc
}

// newPreviewWorker starts `workers` render goroutines over one queue. The queue holds at most one pending candidate per
// document.
func newPreviewWorker(parent context.Context, workers int, render func(context.Context, previewCandidate)) *previewWorker {
	ctx, cancel := context.WithCancel(parent)
	w := &previewWorker{
		ctx: ctx, stop: cancel, render: render, wake: make(chan struct{}, workers),
		active: map[model.DocumentID]previewCandidate{}, cancel: map[model.DocumentID]context.CancelFunc{},
	}
	for range workers {
		w.done.Go(func() { w.run(render) })
	}
	return w
}

func (w *previewWorker) close() {
	w.stop()
	w.done.Wait()
}

func (w *previewWorker) offer(c previewCandidate) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return false
	}
	if c.wasPublished() {
		return true
	}
	final := c.final
	c.final = false // scheduling intent is not part of the work identity
	slot := slices.IndexFunc(w.queue, func(pending previewCandidate) bool { return pending.id == c.id })
	active, drawing := w.active[c.id]
	sameActive := drawing && active == c
	if sameActive && !final {
		return true
	}
	if drawing && !sameActive {
		w.cancel[c.id]()
	}
	if slot >= 0 {
		w.queue[slot] = c
		return true
	}
	w.queue = append(w.queue, c)
	select {
	case w.wake <- struct{}{}:
	default: // every render goroutine already has a wake-up pending
	}
	return true
}

func (w *previewWorker) invalidate(id model.DocumentID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = slices.DeleteFunc(w.queue, func(c previewCandidate) bool { return c.id == id })
	if cancel, drawing := w.cancel[id]; drawing {
		cancel()
	}
}

func (w *previewWorker) next() (previewCandidate, context.Context, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A document already being drawn waits until that draw exits.
	i := slices.IndexFunc(w.queue, func(c previewCandidate) bool { _, drawing := w.active[c.id]; return !drawing })
	if w.ctx.Err() != nil || i < 0 {
		return previewCandidate{}, nil, false
	}
	candidate := w.queue[i]
	w.queue = slices.Delete(w.queue, i, i+1)
	ctx, cancel := context.WithCancel(w.ctx)
	w.active[candidate.id], w.cancel[candidate.id] = candidate, cancel
	return candidate, ctx, true
}

func (w *previewWorker) run(render func(context.Context, previewCandidate)) {
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.wake:
			for {
				candidate, ctx, ok := w.next()
				if !ok {
					break
				}
				// A final release may queue the active revision once. Skip it
				// if the in-flight attempt published the artifact.
				if !candidate.wasPublished() {
					render(ctx, candidate)
				}
				w.mu.Lock()
				w.cancel[candidate.id]()
				delete(w.cancel, candidate.id)
				delete(w.active, candidate.id)
				w.mu.Unlock()
			}
		}
	}
}

// PreviewSnapshotLimit leaves the configured byte limit to the checkpoint store.
const PreviewSnapshotLimit = 0

func newDocumentPreviewWorker(ctx context.Context, deps Deps, logger *zap.Logger) *previewWorker {
	return newPreviewWorker(ctx, runtime.GOMAXPROCS(0), documentPreviewFor(deps, logger).run)
}

func documentPreviewFor(deps Deps, logger *zap.Logger) documentPreview {
	return documentPreview{
		saved: savedProjection{metadata: deps.Metadata, checkpoints: deps.PreviewCheckpoint, maxBytes: PreviewSnapshotLimit},
		files: deps.PreviewFiles, metadata: deps.PreviewMetadata, logger: logger, origin: deps.FileOrigin,
	}
}

// RecoverPreviews publishes missing saved derivatives once in document order.
func RecoverPreviews(ctx context.Context, deps Deps, documents []uuid.UUID, logger *zap.Logger) {
	preview := documentPreviewFor(deps, logger)
	for _, id := range documents {
		if ctx.Err() != nil {
			return
		}
		preview.run(ctx, previewCandidate{id: model.DocumentID(id.String()), missing: true})
	}
}

type documentPreview struct {
	saved    savedProjection
	files    port.PreviewFiles
	metadata port.PreviewMetadata
	logger   *zap.Logger
	origin   string
}

func (s previewFileSource) load(ctx context.Context, locator string, need image.Point, limit int64) (string, []byte, error) {
	asset, err := s.asset(ctx, locator, need, limit)
	return asset.mime, asset.bytes, err
}

// An invisible Markdown reference definition keeps blanks nonzero and
// keeps an iframe-first body classified as text/plain by file-service.
// The direct memo endpoint returns unwrapped Markdown.
const memoPreviewHeader = "[//alkemio-preview-v1//]: # (Generated memo preview)\n\n"

func (p documentPreview) render(ctx context.Context, id uuid.UUID, c previewCandidate, meta model.Metadata, body []byte) ([]byte, []uuid.UUID, error) {
	doc := c.live
	if doc == nil {
		decoded, err := decodeProjection(ctx, c.id, body)
		if err != nil {
			return nil, nil, err
		}
		defer decoded.Destroy()
		doc = decoded
	}
	checkpoint, _ := uuid.Parse(meta.ContentPointer)
	src := previewFileSource{files: p.files, bucket: meta.StorageBucketID, checkpoint: checkpoint, origin: p.origin}
	var keep []uuid.UUID
	if c.final && p.metadata != nil {
		keep = append([]uuid.UUID{}, collaborationRefs(doc, referenceKind(c.kind), p.origin)...)
	}
	if c.kind == model.ContentTypeMemo {
		md, err := renderSavedMemo(ctx, doc)
		if err != nil {
			return nil, nil, logging.Diagnostic("project memo Markdown").Wrap(err)
		}
		return []byte(memoPreviewHeader + md), keep, nil
	}
	if p.metadata != nil {
		names, err := p.metadata.FileIDs(ctx, id)
		src.filesOwned = names
		if err != nil {
			return nil, nil, err
		}
		src.verifyOwner = true
	}
	var crop *whiteboardrender.Crop
	if meta.PreviewMode != "auto" {
		crop = (*whiteboardrender.Crop)(&meta.PreviewCrop)
	}
	rendered, err := whiteboardrender.RenderPreview(ctx, doc, crop, src.load, func(err error) {
		p.logger.Warn("whiteboard preview omitted content", zap.String("stage", "render"), zap.Stringer("document_id", id), logging.ErrorDetails(err))
	})
	return rendered, keep, err
}

func (p documentPreview) run(ctx context.Context, candidate previewCandidate) {
	if p.publish(ctx, candidate) && candidate.published != nil {
		candidate.published.Store(true)
	}
}

func (p documentPreview) log(stage, outcome string, variant previewVariant) {
	p.logger.Info("document preview", zap.String("stage", stage), zap.String("outcome", outcome),
		zap.String("variant", string(variant)))
}

func (p documentPreview) publish(ctx context.Context, c previewCandidate) (published bool) {
	id, ok := c.documentUUID()
	if !ok {
		return false
	}
	meta, body, err := p.currentSource(ctx, c)
	if c.missing {
		if meta.PreviewFileID != nil {
			return false
		}
		defer func() {
			if !published {
				p.deferRecovery(ctx, id, meta, err)
			}
		}()
		c.kind, c.fingerprint = meta.ContentType, sha256.Sum256(body)
	}
	if err != nil {
		p.logSourceFailure(c, id, err)
		return false
	}
	publish := c.draws(meta)
	if !publish && (!c.final || p.metadata == nil) {
		return false
	}
	rendered, keep, renderErr := p.render(ctx, id, c, meta, body)
	err = errors.Join(renderErr, ctx.Err())
	if err != nil {
		p.logger.Error("render collaboration preview", zap.Stringer("document_id", id),
			zap.Bool("cleanup_skipped", c.final && p.metadata != nil), logging.ErrorDetails(err))
		return false
	}
	return p.publishCurrent(ctx, id, c, meta, keep, rendered)
}

func (p documentPreview) logSourceFailure(c previewCandidate, id uuid.UUID, err error) {
	switch {
	case c.missing:
		p.logger.Error("load collaboration preview source", zap.Stringer("document_id", id), logging.ErrorDetails(err))
	case c.final && p.metadata != nil:
		p.logger.Error("collaboration cleanup skipped: load preview source", zap.Stringer("document_id", id), logging.ErrorDetails(err))
	default:
		p.log("source", "unavailable-or-stale", "")
	}
}

func (p documentPreview) deferRecovery(ctx context.Context, id uuid.UUID, meta model.Metadata, cause error) {
	if ctx.Err() != nil || p.metadata == nil || meta.ContentPointer == "" {
		return
	}
	retryAt := time.Now().Add(PreviewRecoveryInterval)
	if errors.Is(cause, persistence.ErrCorrupt) || errors.Is(cause, whiteboardrender.ErrInvalidScene) {
		retryAt = time.Time{} // the adapter records infinity until the checkpoint or crop changes
	}
	if err := p.metadata.DeferPreview(ctx, id, meta, retryAt); err != nil {
		p.logger.Warn("record collaboration preview refusal", logging.ErrorDetails(err))
	}
}

//nolint:gocyclo // One current-revision check covers both the close and preview writes.
func (p documentPreview) publishCurrent(ctx context.Context, id uuid.UUID, c previewCandidate, meta model.Metadata, keep []uuid.UUID, content []byte) bool {
	canonical, _, err := p.currentSource(ctx, c)
	if err != nil || canonical.ContentPointer != meta.ContentPointer ||
		canonical.StorageBucketID != meta.StorageBucketID {
		switch {
		case c.missing:
			p.logger.Error("verify collaboration preview source", zap.Stringer("document_id", id),
				logging.ErrorDetails(errors.Join(ErrSavedContent, err)))
		case c.final && p.metadata != nil:
			p.logger.Error("collaboration cleanup skipped: preview source unavailable or changed",
				zap.Stringer("document_id", id), logging.ErrorDetails(err), zap.Bool("source_changed", err == nil))
		default:
			p.log("publish", "stale", "")
		}
		return false
	}
	if c.missing && canonical.PreviewFileID != nil {
		return false
	}
	if keep != nil {
		if err := p.metadata.RetireFiles(ctx, id, keep); err != nil {
			p.logger.Error("retire unused collaboration files", zap.Stringer("document_id", id), logging.ErrorDetails(err))
		}
	}
	if !c.draws(canonical) || canonical.PreviewMode != meta.PreviewMode || canonical.PreviewCrop != meta.PreviewCrop {
		return false
	}
	variant := previewFull
	if c.kind == model.ContentTypeMemo {
		variant = previewMarkdown
	}
	switch {
	case canonical.PreviewFileID != nil:
		err = p.files.ReplacePreview(ctx, *canonical.PreviewFileID, variant.mediaType(), content)
	case p.metadata != nil:
		var file uuid.UUID
		file, err = p.files.CreatePreview(ctx, meta.StorageBucketID, variant.mediaType(), content)
		if err == nil {
			err = p.metadata.AttachPreview(ctx, id, file, canonical, c.fingerprint)
		}
	default:
		return false
	}
	if err != nil {
		p.logger.Warn("publish collaboration preview", zap.Stringer("document_id", id), logging.ErrorDetails(err))
	}
	return err == nil
}

// draws: auto and custom previews follow every save; a fixed one is drawn only when none exists. A settings change
// clears the preview, so every render path (offer, save, final render, recovery) then draws it again.
func (c previewCandidate) draws(meta model.Metadata) bool {
	return !c.wasPublished() && !c.oversized && (meta.PreviewMode != "fixed" || meta.PreviewFileID == nil)
}

func (p documentPreview) currentSource(ctx context.Context, c previewCandidate) (model.Metadata, []byte, error) {
	if c.live != nil {
		// The last persisted document stays in this room until close finishes.
		meta, err := p.saved.metadata.Load(ctx, c.id)
		return meta, nil, err
	}
	meta, body, err := p.saved.load(ctx, c.id, c.kind)
	if err == nil && (!c.missing || c.fingerprint != [sha256.Size]byte{}) && sha256.Sum256(body) != c.fingerprint {
		err = ErrSavedContent
	}
	return meta, body, err
}
