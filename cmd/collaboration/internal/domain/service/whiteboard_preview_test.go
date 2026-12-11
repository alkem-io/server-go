package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/logging"
)

func previewTestCandidate(id model.DocumentID, content string) previewCandidate {
	return previewCandidate{id: id, kind: model.ContentTypeWhiteboard, fingerprint: sha256.Sum256([]byte(content))}
}

func TestFinalPreviewOfferCoversOnlyAnUnsuccessfulActivePublication(t *testing.T) {
	for _, result := range []string{"success", "failed", "invalidated"} {
		t.Run(result, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := previewTestCandidate("released", "final saved content")
				c.published = new(atomic.Bool)
				resume := make(chan struct{})
				calls := 0
				worker := newPreviewWorker(context.Background(), 1, func(ctx context.Context, got previewCandidate) {
					calls++
					if calls == 1 {
						select {
						case <-resume:
							if result == "success" {
								got.published.Store(true)
							}
						case <-ctx.Done():
						}
					}
				})
				defer worker.close()
				if !worker.offer(c) {
					t.Fatal("initial offer refused")
				}
				synctest.Wait()
				c.final = true
				if calls != 1 || !worker.offer(c) {
					t.Fatal("final release failed to retain its in-flight revision")
				}
				if result == "invalidated" {
					worker.invalidate(c.id)
				}
				close(resume)
				synctest.Wait()
				want := 1
				if result == "failed" {
					want++
				}
				if calls != want {
					t.Fatalf("publication attempts = %d, want %d", calls, want)
				}
			})
		})
	}
}

func TestPreviewWorkerCoalescesBoundsAndInvalidates(t *testing.T) {
	started := make(chan previewCandidate, 5)
	release := make(chan struct{})
	worker := newPreviewWorker(context.Background(), 2, func(ctx context.Context, candidate previewCandidate) {
		started <- candidate
		select {
		case <-ctx.Done():
		case <-release:
		}
	})
	t.Cleanup(worker.close)
	read := func(want previewCandidate) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("projection candidate = %+v, want %+v", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("render did not start")
		}
	}
	first := previewTestCandidate("running", "first content")
	published := previewTestCandidate("published", "unchanged content")
	published.published = new(atomic.Bool)
	published.published.Store(true)
	b := previewTestCandidate("pending", "old")
	c := previewTestCandidate("cancelled", "content")
	newB := previewTestCandidate("pending", "new")
	if !worker.offer(first) {
		t.Fatal("first offer should be accepted")
	}
	read(first)
	if !worker.offer(published) || !worker.offer(b) || !worker.offer(c) || !worker.offer(newB) {
		t.Fatal("pending boards or a newer revision did not fit")
	}
	if worker.offer(previewTestCandidate("overflow", "content")) {
		t.Fatal("accepted work beyond the pending bound")
	}
	worker.invalidate(c.id)
	worker.invalidate(first.id) // cancels a running job without waiting for it
	read(newB)
	close(release)
	worker.close()
	if worker.offer(first) {
		t.Fatal("worker accepted an offer after shutdown")
	}
	select {
	case got := <-started:
		t.Fatalf("unexpected render of removed/duplicate work: %+v", got)
	default:
	}
}

func TestPreviewWorkerKeepsRefreshAfterSavedOffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := previewTestCandidate("board", "before settings change")
		refresh := previewCandidate{id: old.id, kind: old.kind, refresh: true}
		saved := previewTestCandidate(old.id, "after settings change")
		release := make(chan struct{})
		var started []previewCandidate
		worker := newPreviewWorker(context.Background(), 1, func(ctx context.Context, candidate previewCandidate) {
			started = append(started, candidate)
			if candidate == old {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		})
		defer worker.close()
		if !worker.offer(old) {
			t.Fatal("initial save refused")
		}
		synctest.Wait()
		if !worker.offer(refresh) || !worker.offer(saved) {
			t.Fatal("refresh or subsequent save refused")
		}
		synctest.Wait()
		if !slices.Equal(started, []previewCandidate{old}) {
			t.Fatalf("the refresh must wait for the in-flight write: %+v", started)
		}
		close(release)
		synctest.Wait()
		if !slices.Equal(started, []previewCandidate{old, refresh}) {
			t.Fatalf("a save displaced the pending refresh: %+v", started)
		}
	})
}

func TestFinalPreviewOrdersSameDocumentWithoutHoldingOtherDocuments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := previewTestCandidate("board", "active")
		refresh := previewCandidate{id: old.id, kind: old.kind, refresh: true, completed: make(chan struct{})}
		other := previewTestCandidate("other board", "saved")
		release := make(chan struct{})
		var started []previewCandidate
		worker := newPreviewWorker(context.Background(), 2, func(ctx context.Context, candidate previewCandidate) {
			started = append(started, candidate)
			if candidate == old {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		})
		defer worker.close()
		if !worker.offer(old) {
			t.Fatal("initial save refused")
		}
		synctest.Wait()
		prior := worker.reserveFinal(old.id)
		if prior == nil || !worker.offer(refresh) || !worker.offer(other) {
			t.Fatal("closing the room lost a pending refresh or an unrelated save")
		}
		close(release)
		<-prior
		synctest.Wait()
		if !slices.Equal(started, []previewCandidate{old, other}) {
			t.Fatalf("the final render must only hold its own document: %+v", started)
		}
		worker.finishFinal(old.id)
		<-refresh.completed
		synctest.Wait()
		if !slices.Equal(started, []previewCandidate{old, other, refresh}) {
			t.Fatalf("the refresh did not run after the final render: %+v", started)
		}
	})
}

func TestPreviewWorkerNewRevisionCancelsAnOlderRender(t *testing.T) {
	cancelled := make(chan struct{})
	started := make(chan previewCandidate, 2)
	a := previewTestCandidate("same", "1")
	b := previewTestCandidate("same", "2")
	worker := newPreviewWorker(context.Background(), 1, func(ctx context.Context, candidate previewCandidate) {
		started <- candidate
		if candidate == a {
			<-ctx.Done()
			close(cancelled)
		}
	})
	t.Cleanup(worker.close)
	worker.offer(a)
	select {
	case got := <-started:
		if got != a {
			t.Fatalf("started %+v, want old revision", got)
		}
	case <-time.After(time.Second):
		t.Fatal("first render did not start")
	}
	worker.offer(a)
	worker.offer(b)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("superseded projection stayed active")
	}
	select {
	case got := <-started:
		if got != b {
			t.Fatalf("started %+v, want newer revision", got)
		}
	case <-time.After(time.Second):
		t.Fatal("new projection did not start")
	}
}

func TestPreviewWorkerCancelsActiveRevisionWhenReplacingItsQueuedFinalOffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := previewTestCandidate("same", "old revision")
		newer := previewTestCandidate("same", "newer revision")
		var started []previewCandidate
		worker := newPreviewWorker(context.Background(), 1, func(ctx context.Context, candidate previewCandidate) {
			started = append(started, candidate)
			if candidate == old {
				<-ctx.Done()
			}
		})
		defer worker.close()
		if !worker.offer(old) {
			t.Fatal("first offer refused")
		}
		synctest.Wait()
		final := old
		final.final = true
		if !worker.offer(final) {
			t.Fatal("final offer refused")
		}
		synctest.Wait()
		if !slices.Equal(started, []previewCandidate{old}) || worker.offer(previewTestCandidate("other", "unrelated")) {
			t.Fatal("same-revision final offer must wait in the queue without interrupting the active attempt")
		}
		if !worker.offer(newer) {
			t.Fatal("newer revision did not replace the queued final offer")
		}
		synctest.Wait()
		if !slices.Equal(started, []previewCandidate{old, newer}) {
			t.Fatalf("obsolete render blocked the newer revision: started %v", started)
		}
	})
}

type blockedPreviewCreation struct {
	previewFilesFixture
	started, stopped, release chan struct{}
}

func (f *blockedPreviewCreation) ReplacePreview(ctx context.Context, _ uuid.UUID, mediaType string, _ []byte) error {
	if mediaType != "text/plain" {
		return errors.New("expected memo preview")
	}
	close(f.started)
	<-ctx.Done()
	close(f.stopped)
	<-f.release
	return ctx.Err()
}

func TestManagerOwnerInvalidationCancelsAnActiveMemoPublication(t *testing.T) {
	deps := newTestDeps()
	files := &blockedPreviewCreation{started: make(chan struct{}), stopped: make(chan struct{}), release: make(chan struct{})}
	deps.PreviewFiles, deps.PreviewCheckpoint = files, deps.store
	m := NewManager(context.Background(), deps.Deps, fastConfig(), nil, zap.NewNop())
	t.Cleanup(m.Close)
	defer close(files.release)
	id := model.DocumentID(uuid.NewString())
	if err := m.PreRegister(t.Context(), model.Metadata{
		ID: id, ContentType: model.ContentTypeMemo, ContentPointer: uuid.NewString(),
		StorageBucketID: uuid.New(), Migrated: true, PreviewMode: "auto", PreviewFileID: new(uuid.New()),
	}); err != nil {
		t.Fatal(err)
	}
	doc := ycrdt.NewDoc("memo-before-owner-removal")
	defer doc.Destroy()
	doc.GetXMLFragment(memoRoot).Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("paragraph")})
	state, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := deps.putState(t.Context(), string(id), state); err != nil {
		t.Fatal(err)
	}
	candidate := previewCandidate{id: id, kind: model.ContentTypeMemo, fingerprint: sha256.Sum256(state)}
	m.offerPreview(candidate)
	select {
	case <-files.started:
	case <-time.After(time.Second):
		t.Fatal("memo publication did not start")
	}
	if err := m.CloseDeleted(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-files.stopped:
	case <-time.After(time.Second):
		t.Fatal("owner invalidation did not cancel artifact creation")
	}
	// Even if a closing room had acquired the candidate before the event, it
	// cannot race the invalidation to enqueue it again.
	candidate.fingerprint = [sha256.Size]byte{1}
	m.offerPreview(candidate)
	m.previews.mu.Lock()
	defer m.previews.mu.Unlock()
	if len(m.previews.queue) != 0 || m.previews.active == candidate {
		t.Fatal("tombstoned document accepted derivative work")
	}
}

func TestMemoPublicationRefusesMisidentifiedSourceAndMalformedTree(t *testing.T) {
	for _, invalid := range []string{"invalid id", "unexpected type", "wrong stored type", "missing source", "missing bucket", "corrupt checkpoint", "unsupported tree"} {
		t.Run(invalid, func(t *testing.T) {
			id, bucket := uuid.New(), uuid.New()
			meta := model.Metadata{
				ID: model.DocumentID(id.String()), ContentType: model.ContentTypeMemo,
				ContentPointer: uuid.NewString(), StorageBucketID: bucket, PreviewMode: "auto",
			}
			doc := ycrdt.NewDoc("ineligible-memo")
			defer doc.Destroy()
			root := doc.GetXMLFragment(memoRoot)
			if invalid == "unsupported tree" {
				root.Push(ycrdt.ArrayAny{ycrdt.NewYXmlElement("unsupported")})
			}
			state, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
			if err != nil {
				t.Fatal(err)
			}
			if invalid == "corrupt checkpoint" {
				state = []byte("not a valid v2 update")
			}
			c := previewCandidate{id: meta.ID, kind: model.ContentTypeMemo, fingerprint: sha256.Sum256(state)}
			files := &previewFilesFixture{}
			var metadataErr error
			switch invalid {
			case "invalid id":
				c.id = "not a document identifier"
			case "unexpected type":
				c.kind = model.ContentType("unsupported")
			case "wrong stored type":
				meta.ContentType = model.ContentTypeWhiteboard
			case "missing source":
				metadataErr = model.ErrNotFound
			case "missing bucket":
				meta.StorageBucketID = uuid.Nil
			}
			preview := documentPreview{
				files: files, logger: zap.NewNop(),
				saved: savedProjection{
					metadata: projectionIndex{load: func(context.Context, model.DocumentID) (model.Metadata, error) {
						return meta, metadataErr
					}},
					checkpoints: projectionCheckpoint{load: func(context.Context, backend.DocumentID) (persistence.Checkpoint, error) {
						return persistence.Checkpoint{Update: state, Encoding: persistence.EncodingV2}, nil
					}},
					maxBytes: PreviewSnapshotLimit,
				},
			}
			// Both mutating methods on files deliberately panic if reached.
			preview.run(t.Context(), c)
		})
	}
}

func TestPreviewLogsTypedDocumentAndClassifiedFailure(t *testing.T) {
	id := uuid.New()
	meta := model.Metadata{ID: model.DocumentID(id.String()), ContentType: model.ContentTypeWhiteboard, PreviewMode: "auto"}
	doc := ycrdt.NewDoc("invalid-background")
	defer doc.Destroy()
	const privateValue = "private scene or upstream response"
	doc.GetMap("appState").Set("viewBackgroundColor", privateValue)
	update, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		cause  error
		detail string
	}{
		{"read", logging.Diagnostic("checkpoint fetch refused").Wrap(errors.New(privateValue)), "checkpoint fetch refused"},
		{"render", nil, "invalid whiteboard background color"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			preview := documentPreview{
				logger: logging.New(&out, "collaboration", logging.Settings{}),
				saved: savedProjection{
					metadata: projectionIndex{load: func(context.Context, model.DocumentID) (model.Metadata, error) {
						return meta, nil
					}},
					checkpoints: projectionCheckpoint{load: func(context.Context, backend.DocumentID) (persistence.Checkpoint, error) {
						return persistence.Checkpoint{Encoding: persistence.EncodingV2, Update: update}, tc.cause
					}},
					maxBytes: PreviewSnapshotLimit,
				},
			}
			if preview.publish(t.Context(), previewCandidate{id: meta.ID, missing: true}) {
				t.Fatal("invalid preview source was published")
			}
			logged := out.String()
			if !strings.Contains(logged, `"document_id":"`+id.String()+`"`) ||
				!strings.Contains(logged, tc.detail) || strings.Contains(logged, privateValue) {
				t.Fatalf("preview diagnostic did not retain just its safe fields: %s", logged)
			}
		})
	}
}
