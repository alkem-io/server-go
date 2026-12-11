package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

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
	completed   chan struct{}
	final       bool
	missing     bool
	refresh     bool
	live        *ycrdt.Doc // used synchronously by the closing room
	savedBytes  int
}

func (c previewCandidate) wasPublished() bool {
	return c.published != nil && c.published.Load()
}

// A settings refresh lets the current publication finish and must finish in turn.
func (c previewCandidate) supersedes(active previewCandidate) bool {
	return c.id == active.id && c != active && !c.refresh && !active.refresh
}

func (c previewCandidate) complete() {
	if c.completed != nil {
		close(c.completed)
	}
}

const previewSaveWindow = 5 * time.Second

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
			candidate.live, candidate.savedBytes = r.doc, r.docBytes
		}
		r.deps.offerPreview(candidate)
	}
}

func (c previewCandidate) documentUUID() (uuid.UUID, bool) {
	id, err := uuid.Parse(string(c.id))
	return id, err == nil && id != uuid.Nil && (c.missing || c.kind == model.ContentTypeMemo || c.kind == model.ContentTypeWhiteboard)
}

// previewWorker owns one render goroutine and a short FIFO of compact saved
// candidates. A closing room reserves its document until its final render and cleanup finish.
type previewWorker struct {
	render     func(context.Context, previewCandidate)
	ctx        context.Context //nolint:containedctx // The preview worker owns cancellable publication.
	stop       context.CancelFunc
	wake       chan struct{}
	done       chan struct{}
	mu         sync.Mutex
	queue      []previewCandidate
	active     previewCandidate
	activeDone chan struct{}
	cancel     context.CancelFunc
	finalizing map[model.DocumentID]bool
}

func newPreviewWorker(parent context.Context, capacity int, render func(context.Context, previewCandidate)) *previewWorker {
	ctx, cancel := context.WithCancel(parent)
	w := &previewWorker{
		ctx: ctx, stop: cancel, render: render, wake: make(chan struct{}, 1), done: make(chan struct{}),
		queue: make([]previewCandidate, 0, capacity), finalizing: make(map[model.DocumentID]bool),
	}
	go w.run(render)
	return w
}

func (w *previewWorker) close() {
	w.stop()
	<-w.done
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
	sameActive := w.cancel != nil && w.active == c
	if sameActive && !final {
		return true
	}
	if slot < 0 && len(w.queue) == cap(w.queue) {
		return false
	}
	if slot >= 0 && w.queue[slot].refresh && !c.refresh {
		return true // The refresh loads the latest saved checkpoint.
	}
	if w.cancel != nil && c.supersedes(w.active) {
		w.cancel()
	}
	if slot >= 0 {
		w.queue[slot].complete()
		w.queue[slot] = c
		return true
	}
	w.queue = append(w.queue, c)
	w.notify()
	return true
}

func (w *previewWorker) notify() {
	select {
	case w.wake <- struct{}{}:
	default: // the one wake-up already covers all pending candidates
	}
}

func (w *previewWorker) invalidate(id model.DocumentID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = slices.DeleteFunc(w.queue, func(c previewCandidate) bool {
		if c.id != id {
			return false
		}
		c.complete()
		return true
	})
	if w.cancel != nil && w.active.id == id {
		w.cancel()
	}
}

// reserveFinal keeps refreshes for this document behind its closing room's cleanup.
func (w *previewWorker) reserveFinal(id model.DocumentID) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.finalizing[id] = true
	w.queue = slices.DeleteFunc(w.queue, func(c previewCandidate) bool { return c.id == id && !c.refresh })
	if w.active.id != id {
		return nil
	}
	return w.activeDone
}

func (w *previewWorker) finishFinal(id model.DocumentID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.finalizing, id)
	w.notify()
}

func (w *previewWorker) next() (previewCandidate, context.Context, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	slot := slices.IndexFunc(w.queue, func(c previewCandidate) bool { return !w.finalizing[c.id] })
	if w.ctx.Err() != nil || slot < 0 {
		return previewCandidate{}, nil, false
	}
	w.active = w.queue[slot]
	w.activeDone = make(chan struct{})
	w.queue = slices.Delete(w.queue, slot, slot+1)
	ctx, cancel := context.WithCancel(w.ctx)
	w.cancel = cancel
	return w.active, ctx, true
}

func (w *previewWorker) run(render func(context.Context, previewCandidate)) {
	defer close(w.done)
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
				w.cancel()
				w.cancel = nil
				w.active = previewCandidate{}
				close(w.activeDone)
				candidate.complete()
				w.mu.Unlock()
			}
		}
	}
}

// PreviewSnapshotLimit bounds saved derivative reads without changing editing or persistence capacity.
const PreviewSnapshotLimit = 1 << 20

func newDocumentPreviewWorker(ctx context.Context, deps Deps, logger *zap.Logger) *previewWorker {
	return newPreviewWorker(ctx, 4, documentPreviewFor(deps, logger).run)
}

func documentPreviewFor(deps Deps, logger *zap.Logger) documentPreview {
	return documentPreview{
		saved: savedProjection{metadata: deps.Metadata, checkpoints: deps.PreviewCheckpoint, maxBytes: PreviewSnapshotLimit},
		files: deps.PreviewFiles, metadata: deps.PreviewMetadata, logger: logger,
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
}

func renderBoardPreview(ctx context.Context, doc *ycrdt.Doc, src previewFileSource, crop *whiteboardrender.Crop) ([]byte, error) {
	return whiteboardrender.RenderCrop(ctx, doc, crop, func(ctx context.Context, locator string, limit int64) (string, []byte, error) {
		if src.collect != nil {
			src.collect(locator)
		}
		asset, err := src.asset(ctx, locator, limit)
		return asset.mime, asset.bytes, err
	})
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
	src := previewFileSource{files: p.files, bucket: meta.StorageBucketID, checkpoint: checkpoint}
	var keep []uuid.UUID
	if c.final && p.metadata != nil {
		keep = []uuid.UUID{}
		src.collect = func(locator string) {
			if file := previewFileID(locator); file != uuid.Nil {
				keep = append(keep, file)
			}
		}
	}
	if c.kind == model.ContentTypeMemo {
		md, err := renderSavedMemo(ctx, doc, src.collect)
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
	var settings struct{ Coordinates *whiteboardrender.Crop }
	if meta.PreviewMode != "auto" && len(meta.PreviewSettings) != 0 {
		if err := json.Unmarshal(meta.PreviewSettings, &settings); err != nil {
			return nil, nil, err
		}
	}
	rendered, err := renderBoardPreview(ctx, doc, src, settings.Coordinates)
	return rendered, keep, err
}

func (p documentPreview) run(ctx context.Context, candidate previewCandidate) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if p.publish(ctx, candidate) && candidate.published != nil {
		candidate.published.Store(true)
	}
}

func (p documentPreview) log(stage, outcome string, variant previewVariant) {
	p.logger.Info("document preview", zap.String("stage", stage), zap.String("outcome", outcome),
		zap.String("variant", string(variant)))
}

func (p documentPreview) publish(ctx context.Context, c previewCandidate) bool {
	id, ok := c.documentUUID()
	if !ok {
		return false
	}
	meta, body, err := p.currentSource(ctx, c)
	if err != nil {
		switch {
		case c.missing:
			p.logger.Error("load collaboration preview source", zap.Stringer("document_id", id), logging.ErrorDetails(err))
		case c.final && p.metadata != nil:
			p.logger.Error("collaboration cleanup skipped: load preview source", zap.Stringer("document_id", id), logging.ErrorDetails(err))
		default:
			p.log("source", "unavailable-or-stale", "")
		}
		return false
	}
	if c.missing && meta.PreviewFileID != nil {
		return false
	}
	if c.missing || c.refresh {
		c.kind, c.fingerprint = meta.ContentType, sha256.Sum256(body)
	}
	publish := c.shouldPublish(meta)
	if !publish && (!c.final || p.metadata == nil) {
		return false
	}
	rendered, keep, renderErr := p.render(ctx, id, c, meta, body)
	if err := errors.Join(renderErr, ctx.Err()); err != nil {
		p.logger.Error("render collaboration preview", zap.Stringer("document_id", id),
			zap.Bool("cleanup_skipped", c.final && p.metadata != nil), logging.ErrorDetails(err))
		return false
	}
	return p.publishCurrent(ctx, id, c, meta, keep, rendered)
}

//nolint:gocyclo // One current-revision check covers both the close and preview writes.
func (p documentPreview) publishCurrent(ctx context.Context, id uuid.UUID, c previewCandidate, meta model.Metadata, keep []uuid.UUID, content []byte) bool {
	canonical, _, err := p.currentSource(ctx, c)
	if err != nil || canonical.ContentPointer != meta.ContentPointer ||
		canonical.StorageBucketID != meta.StorageBucketID || canonical.Version != meta.Version {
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
	if !c.shouldPublish(canonical) || !bytes.Equal(canonical.PreviewSettings, meta.PreviewSettings) {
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

func (c previewCandidate) shouldPublish(meta model.Metadata) bool {
	if c.wasPublished() || c.savedBytes > PreviewSnapshotLimit {
		return false
	}
	if meta.PreviewMode == "auto" {
		return true
	}
	return meta.ContentType == model.ContentTypeWhiteboard &&
		(meta.PreviewMode == "custom" || meta.PreviewMode == "fixed" && (c.refresh || meta.PreviewFileID == nil))
}

func (p documentPreview) currentSource(ctx context.Context, c previewCandidate) (model.Metadata, []byte, error) {
	if c.live != nil {
		// The last persisted document stays in this room until close finishes.
		meta, err := p.saved.metadata.Load(ctx, c.id)
		return meta, nil, err
	}
	meta, body, err := p.saved.load(ctx, c.id, c.kind)
	if err == nil && (!c.missing && !c.refresh || c.fingerprint != [sha256.Size]byte{}) && sha256.Sum256(body) != c.fingerprint {
		err = ErrSavedContent
	}
	return meta, body, err
}
