package fileservice

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPreviewUsesCanonicalFileHTTP(t *testing.T) {
	bucket, actor, preview := uuid.New(), uuid.New(), uuid.New()
	hash := strings.Repeat("a", 64)
	var replaced bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /internal/file":
			form, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			for _, field := range [][2]string{
				{"displayName", "collaboration-preview.md"}, {"storageBucketId", bucket.String()},
				{"createdBy", actor.String()}, {"temporaryLocation", "true"},
				{"allowedMimeTypes", "text/plain"}, {"maxFileSize", "0"}, {"skipImageProcessing", "true"},
				{"file", "markdown"},
			} {
				part, err := form.NextPart()
				if err != nil {
					t.Error(err)
					return
				}
				raw, err := io.ReadAll(part)
				if err != nil || part.FormName() != field[0] || string(raw) != field[1] {
					t.Errorf("unexpected multipart field %q = %q: %v", part.FormName(), raw, err)
				}
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"`+preview.String()+`"}`)
		case "PUT /internal/file/" + preview.String() + "/content":
			raw, err := io.ReadAll(r.Body)
			if err != nil || string(raw) != "revised" {
				t.Errorf("replacement %q: %v", raw, err)
			}
			replaced = true
			w.WriteHeader(http.StatusNoContent)
		case "GET /internal/file/" + preview.String() + "/meta":
			_, _ = io.WriteString(w, `{"id":"`+preview.String()+`","storageBucketId":"`+bucket.String()+`","externalID":"`+hash+`","mimeType":"text/plain","size":7}`)
		case "GET /internal/blob/" + hash + "/content":
			_, _ = io.WriteString(w, "revised")
		default:
			t.Errorf("unexpected file request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	files, err := NewPreviewFiles(Config{BaseURL: server.URL, Actor: actor, HTTPClient: server.Client()})
	require.NoError(t, err)
	id, err := files.CreatePreview(t.Context(), bucket, "text/plain", []byte("markdown"))
	require.NoError(t, err)
	require.Equal(t, preview, id)
	require.NoError(t, files.ReplacePreview(t.Context(), id, "text/plain", []byte("revised")))
	row, err := files.LookupPreviewAsset(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, bucket, row.BucketID)
	raw, err := files.ReadPreviewAsset(t.Context(), row.ContentHash, row.Size)
	require.NoError(t, err)
	require.Equal(t, "revised", string(raw))
	require.True(t, replaced)
}

// TestPreviewHasNoPrivateSizeBounds: a 9 MiB preview, above the 8 MiB once
// refused, is created and replaced, and a 20 KiB metadata reply, above the
// 16 KiB once cut, decodes. The bucket's own rules bound the file.
func TestPreviewHasNoPrivateSizeBounds(t *testing.T) {
	bucket, preview := uuid.New(), uuid.New()
	large := strings.Repeat("m", 9<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /internal/file":
			// #nosec G120 -- the test server reads the fixture client's own 9 MiB body.
			if err := r.ParseMultipartForm(32 << 20); err != nil || r.FormValue("maxFileSize") != "0" {
				t.Errorf("create form: maxFileSize=%q, %v", r.FormValue("maxFileSize"), err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"`+preview.String()+`"}`)
		case "PUT /internal/file/" + preview.String() + "/content":
			raw, err := io.ReadAll(r.Body)
			if err != nil || len(raw) != len(large) {
				t.Errorf("replacement of %d bytes: %v", len(raw), err)
			}
			w.WriteHeader(http.StatusNoContent)
		case "GET /internal/file/" + preview.String() + "/meta":
			_, _ = io.WriteString(w, `{"id":"`+preview.String()+`","storageBucketId":"`+bucket.String()+
				`","displayName":"`+strings.Repeat("n", 20<<10)+`","mimeType":"text/plain","size":7}`)
		default:
			t.Errorf("unexpected file request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	files, err := NewPreviewFiles(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	require.NoError(t, err)
	id, err := files.CreatePreview(t.Context(), bucket, "text/plain", []byte(large))
	require.NoError(t, err)
	require.NoError(t, files.ReplacePreview(t.Context(), id, "text/plain", []byte(large)))
	row, err := files.LookupPreviewAsset(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, bucket, row.BucketID)
}
