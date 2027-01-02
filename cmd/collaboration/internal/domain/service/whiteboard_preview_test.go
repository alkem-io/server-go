package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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

func TestPreviewWorkerCoalescesAndInvalidates(t *testing.T) {
	started := make(chan previewCandidate, 5)
	release := make(chan struct{})
	worker := newPreviewWorker(context.Background(), 1, func(ctx context.Context, candidate previewCandidate) {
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

// TestPreviewWorkerQueuesEveryDocument: the pending queue has no capacity. Fifty documents offered while the worker is
// blocked on its first render are all rendered once it is free.
func TestPreviewWorkerQueuesEveryDocument(t *testing.T) {
	release, rendered := make(chan struct{}), make(chan model.DocumentID, 51)
	worker := newPreviewWorker(context.Background(), 1, func(_ context.Context, candidate previewCandidate) {
		if candidate.id == "blocking" {
			<-release
		}
		rendered <- candidate.id
	})
	t.Cleanup(worker.close)
	if !worker.offer(previewTestCandidate("blocking", "first")) {
		t.Fatal("first offer refused")
	}
	for i := range 50 {
		if !worker.offer(previewTestCandidate(model.DocumentID(fmt.Sprintf("queued-%d", i)), "content")) {
			t.Fatalf("offer %d refused", i)
		}
	}
	close(release)
	for i := range 51 {
		select {
		case <-rendered:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 51 documents rendered", i)
		}
	}
}

func TestPreviewDrawsFixedOnlyWithoutAPreview(t *testing.T) {
	exists := uuid.New()
	for _, tc := range []struct {
		mode    string
		preview *uuid.UUID
		want    bool
	}{{"fixed", &exists, false}, {"fixed", nil, true}, {"custom", &exists, true}, {"auto", &exists, true}} {
		if got := (previewCandidate{}).draws(model.Metadata{PreviewMode: tc.mode, PreviewFileID: tc.preview}); got != tc.want {
			t.Errorf("%s with preview %v: draws = %v, want %v", tc.mode, tc.preview != nil, got, tc.want)
		}
	}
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
		if !slices.Equal(started, []previewCandidate{old}) {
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

// N render goroutines draw different documents at once, and never one document twice: a newer revision of a document
// still being drawn waits for that draw to exit, even while a goroutine is free.
func TestPreviewWorkerDrawsDocumentsInParallelButEachOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldA, b, c, d := previewTestCandidate("a", "old"), previewTestCandidate("b", "b"), previewTestCandidate("c", "c"), previewTestCandidate("d", "d")
		newA := previewTestCandidate("a", "new")
		release := map[previewCandidate]chan struct{}{oldA: make(chan struct{}), b: make(chan struct{}), c: make(chan struct{})}
		freed := map[previewCandidate]bool{}
		free := func(held previewCandidate) {
			if !freed[held] {
				freed[held] = true
				close(release[held])
			}
		}
		startedCh := make(chan previewCandidate, 8)
		worker := newPreviewWorker(context.Background(), 3, func(_ context.Context, got previewCandidate) {
			startedCh <- got
			if held, ok := release[got]; ok {
				<-held // the old revision ignores its cancellation until released
			}
		})
		defer worker.close()
		defer func() { free(oldA); free(b); free(c) }() // a failed check must not leave draws holding close
		var started []previewCandidate
		drain := func() {
			for {
				select {
				case got := <-startedCh:
					started = append(started, got)
				default:
					return
				}
			}
		}
		for _, candidate := range []previewCandidate{oldA, b, c, d} {
			if !worker.offer(candidate) {
				t.Fatalf("offer %s refused", candidate.id)
			}
		}
		synctest.Wait()
		drain()
		if len(started) != 3 || slices.Contains(started, d) {
			t.Fatalf("started %v, want the first three documents at once and d waiting", started)
		}
		if !worker.offer(newA) {
			t.Fatal("newer revision refused")
		}
		free(b) // b's goroutine takes d
		free(c) // c's goroutine is free, but a is still being drawn
		synctest.Wait()
		drain()
		if slices.Contains(started, newA) || !slices.Contains(started, d) {
			t.Fatalf("started %v: the newer revision must wait for the old draw of a", started)
		}
		free(oldA)
		synctest.Wait()
		drain()
		if started[len(started)-1] != newA {
			t.Fatalf("started %v, want the newer revision after the old draw exited", started)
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
	if len(m.previews.queue) != 0 || m.previews.active[candidate.id] == candidate {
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
