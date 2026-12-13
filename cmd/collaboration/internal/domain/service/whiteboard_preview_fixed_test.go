package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image/color"
	"image/png"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

type replacedPreviews struct {
	*previewFilesFixture
	replaced chan []byte
}

func (r replacedPreviews) ReplacePreview(_ context.Context, _ uuid.UUID, _ string, body []byte) error {
	r.replaced <- body
	return nil
}

func boardState(t *testing.T, fill string) []byte {
	t.Helper()
	doc := ycrdt.NewDoc("board-" + fill)
	defer doc.Destroy()
	elem := ycrdt.NewYMap(nil)
	doc.GetMap("elements").Set("square", elem)
	for key, value := range map[string]any{
		"id": "square", "index": "a0", "type": "rectangle", "x": 0., "y": 0., "width": 250., "height": 100.,
		"opacity": 100., "strokeWidth": 1., "strokeStyle": "solid", "fillStyle": "solid", "strokeColor": fill, "backgroundColor": fill,
	} {
		elem.Set(key, value)
	}
	state, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// A save that commits while a settings offer renders makes the offer's source stale. The save carries the offer, so the
// fixed preview is still redrawn, from the saved content.
func TestFixedPreviewOfferRedrawsAfterASaveDuringIt(t *testing.T) {
	id := model.DocumentID(uuid.NewString())
	existing, pointer, bucket := uuid.New(), uuid.NewString(), uuid.New()
	before, after := boardState(t, "#ff0000"), boardState(t, "#0000ff")
	var mu sync.Mutex
	state := before
	var worker *previewWorker
	offerRead := false
	files := replacedPreviews{&previewFilesFixture{}, make(chan []byte, 2)}
	preview := documentPreview{
		files: files, logger: zap.NewNop(),
		saved: savedProjection{
			metadata: projectionIndex{load: func(context.Context, model.DocumentID) (model.Metadata, error) {
				return model.Metadata{
					ID: id, ContentType: model.ContentTypeWhiteboard, ContentPointer: pointer,
					StorageBucketID: bucket, PreviewMode: "fixed", PreviewFileID: &existing,
				}, nil
			}},
			checkpoints: projectionCheckpoint{load: func(context.Context, backend.DocumentID) (persistence.Checkpoint, error) {
				mu.Lock()
				defer mu.Unlock()
				read := state
				if !offerRead { // the room saves the edited board while the offer renders its first read
					offerRead, state = true, after
					worker.offer(previewCandidate{id: id, kind: model.ContentTypeWhiteboard, fingerprint: sha256.Sum256(after)})
				}
				return persistence.Checkpoint{Update: read, Encoding: persistence.EncodingV2}, nil
			}},
			maxBytes: PreviewSnapshotLimit,
		},
	}
	worker = newPreviewWorker(context.Background(), 2, preview.run)
	defer worker.close()
	if !worker.offer(previewCandidate{id: id, missing: true, offered: true, published: new(atomic.Bool)}) {
		t.Fatal("offer refused")
	}
	select {
	case body := <-files.replaced:
		img, err := png.Decode(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if got := color.NRGBAModel.Convert(img.At(900, 360)); got != (color.NRGBA{B: 255, A: 255}) {
			t.Fatalf("fixed preview was not drawn from the saved board: %v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fixed preview was not redrawn")
	}
}
