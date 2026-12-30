package app_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// TestCoveringImageLevelPicksTheSmallestCopyThatCovers: a renderer reads the smallest cached size level whose copy has the
// pixels the image is drawn at, else the original (#245).
func TestCoveringImageLevelPicksTheSmallestCopyThatCovers(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		width, height         int
		needWidth, needHeight int
		level                 string
	}{
		{"small image in a large box: its original, which no level enlarges", 300, 200, 1800, 1200, ""},
		{"image within the smallest budget", 320, 320, 1, 1, ""},
		{"large photo in a small box", 8660, 5773, 240, 160, "small"},
		{"large photo in a card-sized box", 8660, 5773, 900, 600, "card"},
		{"large photo across a preview", 8660, 5773, 1800, 1200, "screen"},
		{"large portrait photo filling a page column", 4000, 6000, 1059, 1588, ""},
		{"large photo drawn past the screen box", 8660, 5773, 3000, 2000, ""},
		{"unmeasured image: the largest level, fitted as the file service reads it", 0, 0, 240, 160, "screen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.level, app.CoveringImageLevel(tc.width, tc.height, tc.needWidth, tc.needHeight))
		})
	}
	small, _ := app.ImageSizeLevel("small")
	width, height, scaled := small.Fit(8660, 5773)
	require.Equal(t, []any{396, 264, true}, []any{width, height, scaled}, "the budget keeps the proportions")
	screen, _ := app.ImageSizeLevel("screen")
	width, height, scaled = screen.Fit(4000, 6000)
	require.Equal(t, []any{960, 1440, true}, []any{width, height, scaled}, "a portrait fits the box by its height")
}

type imageFiles struct{ file app.FileDownload }

func (f imageFiles) DownloadFile(context.Context, uuid.UUID, app.FileAccessRequest, *[32]byte) (app.FileDownload, error) {
	return f.file, nil
}

func (imageFiles) MediaReference(context.Context, string) ([]app.MediaReference, error) {
	return nil, nil
}

type imageBytes struct {
	*bytes.Reader
	io.Closer
}

type originalCache struct{ opened *int }

func (c originalCache) Open(context.Context, app.Blob, []app.BlobStorage) (app.BlobReader, error) {
	*c.opened++
	return imageBytes{bytes.NewReader([]byte("original")), io.NopCloser(nil)}, nil
}

// TestInternalImageOpensTheLevelItsBoxNeeds: the memo renderer's read asks its box of the recorded size and gets that level's
// cached copy, or the original when no level covers it.
func TestInternalImageOpensTheLevelItsBoxNeeds(t *testing.T) {
	opened, levels := 0, []string{}
	service := &app.FileDownloadService{
		Repository: imageFiles{app.FileDownload{BlobName: "blob", MIME: "image/jpeg", Size: 22 << 20, Width: 8660, Height: 5773}},
		Cache:      originalCache{&opened},
		Variant: func(_ context.Context, level, mime string, blob app.Blob, _ []app.BlobStorage) (app.BlobReader, bool, error) {
			require.Equal(t, []any{"image/jpeg", "blob"}, []any{mime, blob.Name})
			levels = append(levels, level)
			return imageBytes{bytes.NewReader([]byte("copy")), io.NopCloser(nil)}, true, nil
		},
	}
	asked := [2]int{}
	file, reader, err := service.OpenInternalImage(t.Context(), uuid.New(), func(width, height int) (int, int) {
		asked = [2]int{width, height}
		return 900, 600
	})
	require.NoError(t, err)
	require.Equal(t, [2]int{8660, 5773}, asked, "the box is asked of the recorded size")
	require.Equal(t, []any{"card", []string{"card"}, 0}, []any{file.SizeLevel, levels, opened})
	copied, _ := io.ReadAll(reader)
	require.Equal(t, "copy", string(copied))
	file, reader, err = service.OpenInternalImage(t.Context(), uuid.New(), func(int, int) (int, int) { return 3000, 2000 })
	require.NoError(t, err)
	original, _ := io.ReadAll(reader)
	require.Equal(t, []any{"", "original", 1, []string{"card"}}, []any{file.SizeLevel, string(original), opened, levels},
		"no level covers: the original bytes")
}
