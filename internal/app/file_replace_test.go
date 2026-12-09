package app

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type replacingContents struct {
	current     ReplaceableFile
	err         error
	replacement FileReplacement
}

func (c *replacingContents) ReplaceableFile(context.Context, uuid.UUID) (ReplaceableFile, error) {
	return c.current, c.err
}

func (c *replacingContents) ReplaceFileContent(ctx context.Context, replacement FileReplacement, put func(context.Context, string, string) error) (UploadedFile, error) {
	c.replacement = replacement
	if err := put(ctx, "target", replacement.Blob.Name); err != nil {
		return UploadedFile{}, err
	}
	return UploadedFile{ID: replacement.File, Hash: replacement.Blob.Hash, Size: replacement.Blob.Size, MIME: replacement.MIME}, nil
}

// TestReplaceContentKeepsTheStoredTypeAuthoritative: the imported store-and-link rule; a generic detection keeps the stored
// type, a generic stored type takes the detection, a different specific detection, empty content and an oversize body are
// refused before anything is stored.
func TestReplaceContentKeepsTheStoredTypeAuthoritative(t *testing.T) {
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	pdf := []byte("%PDF-1.4\n%%EOF\n")
	for _, tc := range []struct {
		name, stored string
		body         []byte
		limit        int64
		mime         string
		err          error
	}{
		{"generic detection keeps the stored type", docx, plainZip(t), 1 << 20, docx, nil},
		{"matching detection", "application/pdf", pdf, 1 << 20, "application/pdf", nil},
		{"generic stored type takes the detection", "application/octet-stream", pdf, 1 << 20, "application/pdf", nil},
		{"a different specific type is refused", "application/pdf", pngHeader, 1 << 20, "", ErrFileMIME},
		{"empty content is refused", "application/pdf", nil, 1 << 20, "", ErrContentEmpty},
		{"an oversize body is refused", "application/pdf", pdf, 4, "", ErrFileSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, publisher, _ := ingestFixture(nil)
			previous := [32]byte{7}
			contents := &replacingContents{current: ReplaceableFile{MIME: tc.stored, Hash: previous, MaxSize: tc.limit}}
			service.Contents = contents
			file := uuid.New()
			result, err := service.ReplaceContent(t.Context(), file, nil, bytes.NewReader(tc.body))
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				require.Nil(t, publisher.stored, "nothing is stored")
				return
			}
			require.NoError(t, err)
			require.Equal(t, UploadedFile{ID: file, Hash: contents.replacement.Blob.Hash, Size: int64(len(tc.body)), MIME: tc.mime}, result)
			require.Equal(t, previous, contents.replacement.Previous)
			require.Equal(t, tc.body, publisher.stored, "the staged bytes are put under the blob's name")
		})
	}
	service, _, _ := ingestFixture(nil)
	service.Contents = &replacingContents{err: errors.New("unreadable")}
	_, err := service.ReplaceContent(t.Context(), uuid.New(), nil, bytes.NewReader(pdf))
	require.EqualError(t, err, "unreadable")
}
