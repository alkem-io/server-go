//go:build vips

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// storingPublisher stands in for the publication transaction: it puts the staged bytes on the one target and records what
// the ingest published, so the route's normalization is observed without a database.
type storingPublisher struct {
	publication app.FilePublication
	calls       int
}

func (p *storingPublisher) ReplayUpload(context.Context, app.FileUpload) (app.UploadedFile, error) {
	return app.UploadedFile{}, nil
}

func (p *storingPublisher) PublishFile(ctx context.Context, publication app.FilePublication, put func(context.Context, string, string) error) (app.UploadedFile, error) {
	p.calls++
	p.publication = publication
	if err := put(ctx, "target", publication.Blob.Name); err != nil {
		return app.UploadedFile{}, err
	}
	return app.UploadedFile{ID: uuid.New(), Hash: publication.Blob.Hash, Size: publication.Blob.Size, MIME: publication.MIME}, nil
}

// countingStaging counts the stages an upload opens, refuses the stage numbered fail (a full staging disk) and reads what
// its directory still holds.
type countingStaging struct {
	app.BlobStorage
	dir          string
	stages, fail atomic.Int32
}

func (c *countingStaging) Stage(ctx context.Context) (app.StagedBlob, error) {
	if c.stages.Add(1) == c.fail.Load() {
		return nil, syscall.ENOSPC
	}
	return c.BlobStorage.Stage(ctx)
}

func (c *countingStaging) left() int {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return -1
	}
	return len(entries)
}

func vipsUploadServer(t *testing.T, budget int64) (*httptest.Server, *httpadapter.UploadTokenCodec, *storingPublisher, *storage.Local, *countingStaging) {
	t.Helper()
	processor, err := imaging.New(t.Context(), zap.NewNop(), config.FileImaging{PixelBudget: budget})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := httpadapter.NewUploadTokenSigner("vips", private)
	require.NoError(t, err)
	verifier, err := httpadapter.NewUploadTokenVerifier(map[string]ed25519.PublicKey{"vips": public})
	require.NoError(t, err)
	staging := &countingStaging{dir: t.TempDir()}
	staging.BlobStorage, err = storage.NewLocal(t.Context(), staging.dir)
	require.NoError(t, err)
	target, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	publisher := &storingPublisher{}
	ingest := &app.FileIngestService{Publisher: publisher, Staging: staging, Targets: map[string]app.BlobStorage{"target": target}, Images: processor,
		Processing: app.FileProcessing{NormalizeImageMIMEs: []string{"image/heic", "image/heif", "image/webp", "image/png", "image/jpeg", "image/jpg"}}}
	router := chi.NewRouter()
	uploadRoutes(router, &uploadHandler{ingest: ingest, verifier: verifier, stall: 30 * time.Second, logger: zap.NewNop()})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, signer, publisher, target, staging
}

func vipsRequest(t *testing.T, ctx context.Context, server *httptest.Server, signer *httpadapter.UploadTokenCodec, mime string, maxSize int64, body io.Reader) *http.Request {
	t.Helper()
	bucket, actor := uuid.New(), uuid.New()
	token, err := signer.SignUpload(t.Context(), app.UploadClaims{FileID: uuid.New(), Bucket: bucket, Owner: bucket, Requester: actor, Effective: actor, Attributed: actor,
		Action: app.UploadCreateAndAttach, Destination: &app.UploadDestination{Slot: "attachment"}, MaxSize: maxSize, AllowedMIME: []string{"image/heic", "image/heif", "image/jpeg"}}, time.Now())
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/api/storage/"+bucket.String()+"/files", body)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", mime)
	request.Header.Set("Content-Disposition", `attachment; filename="photo"`)
	return request
}

func vipsPut(t *testing.T, server *httptest.Server, signer *httpadapter.UploadTokenCodec, mime string, maxSize int64, body io.Reader) (int, map[string]any) {
	t.Helper()
	response, err := server.Client().Do(vipsRequest(t, t.Context(), server, signer, mime, maxSize, body))
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	var reply map[string]any
	require.NoError(t, json.Unmarshal(raw, &reply), string(raw))
	return response.StatusCode, reply
}

// TestUploadNormalizesImagesThroughTheMountedRoute is the image witness with the vips build: an oriented HEIC and an
// oriented JPEG are stored as upright JPEGs with their upright dimensions in content_metadata, and an image above the pixel
// budget is refused with 413 before anything is published. A HEIC libheif decodes only by seeking back after reading to the
// end (macOS sips) is staged and decoded from that stage, which goes on success, at the size cap and on a client
// abort and on a decode failure; a JPEG still streams through its one stage.
func TestUploadNormalizesImagesThroughTheMountedRoute(t *testing.T) {
	server, signer, publisher, target, staging := vipsUploadServer(t, 100_000_000)
	for _, fixture := range []struct {
		path, mime string
		stages     int32
		size       []int
	}{
		{"../../internal/adapter/imaging/testdata/heic-orientation-6.heic", "image/heic", 2, nil},
		{"../../internal/adapter/imaging/testdata/heic-noise.heic", "image/heic", 2, []int{512, 384}},
		{"../../internal/adapter/imaging/testdata/heic-noise.heic", "image/heif", 2, []int{512, 384}}, // Element Web and X declare HEIF
		{"../../internal/adapter/imaging/testdata/jpg-orientation-6.jpg", "image/jpeg", 1, nil},
	} {
		t.Run(fixture.mime+" "+fixture.path, func(t *testing.T) {
			input, err := os.ReadFile(fixture.path)
			require.NoError(t, err)
			original, err := vips.NewImageFromBuffer(input)
			require.NoError(t, err)
			require.NoError(t, original.AutoRotate())
			width, height := original.Width(), original.Height()
			original.Close()
			if fixture.size != nil {
				require.Equal(t, fixture.size, []int{width, height})
			}

			before := staging.stages.Load()
			status, reply := vipsPut(t, server, signer, fixture.mime, 1<<24, bytes.NewReader(input))
			require.Equal(t, http.StatusCreated, status, reply)
			require.Equal(t, fixture.stages, staging.stages.Load()-before, "a HEIC is decoded from its own input stage, a JPEG streams")
			require.Zero(t, staging.left(), "no stage is left behind")
			require.Equal(t, "image/jpeg", reply["mime"])
			var metadata map[string]any
			require.NoError(t, json.Unmarshal(publisher.publication.Metadata, &metadata))
			require.Equal(t, map[string]any{"format": "image/jpeg", "format_version": float64(1), "imageWidth": float64(width),
				"imageHeight": float64(height)}, metadata)
			stored, err := target.Open(t.Context(), publisher.publication.Blob.Name)
			require.NoError(t, err)
			decoded, err := jpeg.DecodeConfig(stored)
			require.NoError(t, stored.Close())
			require.NoError(t, err)
			require.Equal(t, []int{width, height}, []int{decoded.Width, decoded.Height}, "the stored bytes are the upright JPEG")
		})
	}

	noise, err := os.ReadFile("../../internal/adapter/imaging/testdata/heic-noise.heic")
	require.NoError(t, err)
	calls := publisher.calls
	status, reply := vipsPut(t, server, signer, "image/heic", 50_000, io.MultiReader(bytes.NewReader(noise)))
	require.Equal(t, http.StatusRequestEntityTooLarge, status, reply)
	require.Equal(t, "file_size_limit", reply["error"])
	require.Zero(t, staging.left(), "the size cap leaves no stage")
	status, reply = vipsPut(t, server, signer, "image/heic", 1<<24, bytes.NewReader(noise[:40_000]))
	require.Equal(t, http.StatusUnprocessableEntity, status, reply)
	require.Zero(t, staging.left(), "a decode failure leaves no stage")
	staging.fail.Store(staging.stages.Load() + 2)
	status, reply = vipsPut(t, server, signer, "image/heic", 1<<24, bytes.NewReader(noise))
	require.Equal(t, http.StatusInternalServerError, status, reply)
	require.Zero(t, staging.left(), "a refused input stage discards the upload's stage")
	staging.fail.Store(0)

	ctx, cancel := context.WithCancel(t.Context())
	body, feed := io.Pipe()
	aborted := make(chan error, 1)
	before := staging.stages.Load()
	go func() {
		response, err := server.Client().Do(vipsRequest(t, ctx, server, signer, "image/heic", 1<<24, body))
		if err == nil {
			_ = response.Body.Close()
		}
		aborted <- err
	}()
	_, err = feed.Write(noise[:40_000])
	require.NoError(t, err)
	require.Eventually(t, func() bool { return staging.stages.Load() == before+2 }, 5*time.Second, time.Millisecond,
		"the input is being staged when the client aborts")
	cancel()
	_ = feed.CloseWithError(context.Canceled) // the transport waits for its body writer before Do returns
	require.Error(t, <-aborted)
	require.Eventually(t, func() bool { return staging.left() == 0 }, 5*time.Second, 10*time.Millisecond, "a client abort leaves no stage")
	require.Equal(t, calls, publisher.calls, "nothing is published")

	tight, signer, refusing, _, _ := vipsUploadServer(t, 1)
	input, err := os.ReadFile("../../internal/adapter/imaging/testdata/jpg-orientation-6.jpg")
	require.NoError(t, err)
	status, reply = vipsPut(t, tight, signer, "image/jpeg", 1<<24, bytes.NewReader(input))
	require.Equal(t, http.StatusRequestEntityTooLarge, status)
	require.Equal(t, "image_pixel_limit", reply["error"])
	require.Zero(t, refusing.calls, "nothing is published")
}
