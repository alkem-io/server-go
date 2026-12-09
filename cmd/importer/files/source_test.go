package files

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

func TestImageStageIOAndCancellationAreFatal(t *testing.T) {
	for _, failure := range []string{"open", "detect", "seek", "measure", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			store, err := storage.NewLocal(t.Context(), t.TempDir())
			require.NoError(t, err)
			stage, err := store.Stage(t.Context())
			require.NoError(t, err)
			defer func() { require.NoError(t, stage.Discard()) }()
			_, err = stage.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="12" height="6"></svg>`))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			processor := readingProcessor{}
			if failure == "cancel" {
				processor.cancel = cancel
			}
			_, reason, err := picture(ctx, processor, failingOpenStage{StagedBlob: stage, failure: failure}, reference{})
			require.Empty(t, reason, "local I/O and cancelled runs are not invalid remote images")
			if failure == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, os.ErrPermission)
			}
		})
	}
}

type failingOpenStage struct {
	app.StagedBlob
	failure string
}

func (s failingOpenStage) Open(ctx context.Context) (app.BlobReader, error) {
	if s.failure == "open" {
		return nil, os.ErrPermission
	}
	r, err := s.StagedBlob.Open(ctx)
	return &failingImageReader{BlobReader: r, failure: s.failure}, err
}

type failingImageReader struct {
	app.BlobReader
	failure string
	seeked  bool
}

func (r *failingImageReader) Read(p []byte) (int, error) {
	if r.failure == "detect" || r.failure == "measure" && r.seeked {
		return 0, os.ErrPermission
	}
	return r.BlobReader.Read(p)
}

func (r *failingImageReader) Seek(offset int64, whence int) (int64, error) {
	if r.failure == "seek" {
		return 0, os.ErrPermission
	}
	r.seeked = true
	return r.BlobReader.Seek(offset, whence)
}

type readingProcessor struct {
	app.ImageProcessor
	cancel context.CancelFunc
}

func (p readingProcessor) MeasureDims(_ context.Context, r io.Reader, _ string) (int, int, error) {
	_, err := io.Copy(io.Discard, r)
	if p.cancel != nil {
		p.cancel()
	}
	return 12, 6, err
}
