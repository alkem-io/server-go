package app_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/png"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type previewSource struct {
	app.FileDownloadRepository
	file app.FileDownload
	err  error
}

func (s previewSource) DownloadFile(context.Context, uuid.UUID, app.FileAccessRequest, *[32]byte) (app.FileDownload, error) {
	return s.file, s.err
}

type previewBytes struct{ *bytes.Reader }

func (previewBytes) Close() error { return nil }

type previewCache struct{ content []byte }

func (c previewCache) Open(context.Context, app.Blob, []app.BlobStorage) (app.BlobReader, error) {
	return previewBytes{bytes.NewReader(c.content)}, nil
}

type previewBucket struct {
	max int64
	err error
}

func (b previewBucket) FileBucketLimits(context.Context, uuid.UUID) (app.FileBucketLimits, error) {
	return app.FileBucketLimits{MaxSize: b.max}, b.err
}

type previewDestination struct {
	target      app.OfficePreviewTarget
	lookupError error
	published   bool
}

func (d *previewDestination) OfficePreviewTarget(context.Context, uuid.UUID, uuid.UUID) (app.OfficePreviewTarget, error) {
	return d.target, d.lookupError
}

func (d *previewDestination) PublishOfficePreview(context.Context, app.OfficePreviewTarget, app.TrustedFileStage, uuid.UUID) error {
	d.published = true
	return nil
}

func TestOfficePreviewOnlyPublishesVerifiedBoundedPNG(t *testing.T) {
	ctx := t.Context()
	local, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	source := []byte("committed Office bytes")
	hash := sha256.Sum256(source)
	unavailable := errors.New("storage offline")
	for _, fixture := range []struct {
		name         string
		lookup, read error
		bucket       previewBucket
		sourceHash   [32]byte
		rendered     []byte
		want         error
		render       bool
		publish      bool
	}{
		{name: "deleted document", lookup: domain.ErrNotFound},
		{name: "transient target read", lookup: unavailable, want: unavailable},
		{name: "missing source", read: domain.ErrNotFound, sourceHash: hash, want: domain.ErrNotFound},
		{name: "the source advances before it opens", sourceHash: sha256.Sum256([]byte("previous"))},
		{name: "bucket unavailable", sourceHash: hash, bucket: previewBucket{err: unavailable}, want: unavailable, render: true},
		{name: "renderer exceeds bucket size", sourceHash: hash, bucket: previewBucket{max: 1}, rendered: imageBytes.Bytes(), want: app.ErrFileSize, render: true},
		{name: "renderer supplies non-PNG", sourceHash: hash, bucket: previewBucket{max: 4096}, rendered: []byte("not a PNG"), want: app.ErrFileMIME, render: true},
		{name: "valid preview", sourceHash: hash, bucket: previewBucket{max: 4096}, rendered: imageBytes.Bytes(), render: true, publish: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			id := uuid.New()
			repo := &previewDestination{target: app.OfficePreviewTarget{Document: id, Content: uuid.New(), SourceHash: fixture.sourceHash},
				lookupError: fixture.lookup}
			service := &app.OfficePreviewService{Repository: repo,
				Files: &app.FileDownloadService{Repository: previewSource{file: app.FileDownload{Hash: hash, Size: int64(len(source))}, err: fixture.read},
					Cache: previewCache{content: source}},
				Ingest: &app.FileIngestService{Staging: local, Buckets: fixture.bucket}}
			rendered := false
			err := service.Refresh(ctx, id, uuid.Nil, false, func(_ context.Context, _ string, input io.Reader) (io.ReadCloser, error) {
				rendered = true
				data, err := io.ReadAll(input)
				require.NoError(t, err)
				require.Equal(t, source, data)
				return io.NopCloser(bytes.NewReader(fixture.rendered)), nil
			})
			require.ErrorIs(t, err, fixture.want)
			require.Equal(t, fixture.render, rendered)
			require.Equal(t, fixture.publish, repo.published)
		})
	}
}
