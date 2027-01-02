package fileservice

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/internal/app"
)

// deadlines records how long each request's context had left when it was sent, by method and path.
type deadlines struct {
	next http.RoundTripper
	left map[string]time.Duration
}

func (d *deadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	if at, ok := r.Context().Deadline(); ok {
		d.left[r.Method+" "+r.URL.Path] = time.Until(at)
	}
	return d.next.RoundTrip(r)
}

// TestPreviewUsesCanonicalFileHTTP also checks the calls' deadlines: the metadata read, the create and the replace
// each get their own 30 s, and content reads the File service's own bound on making a level.
func TestPreviewUsesCanonicalFileHTTP(t *testing.T) {
	bucket, actor, preview := uuid.New(), uuid.New(), uuid.New()
	hash := strings.Repeat("a", 64)
	large := strings.Repeat("m", 9<<20) // above the 8 MiB once refused: the bucket's own rules bound the file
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
				{"file", large},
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
			if err != nil || string(raw) != large {
				t.Errorf("replacement %q: %v", raw, err)
			}
			replaced = true
			w.WriteHeader(http.StatusNoContent)
		case "GET /internal/file/" + preview.String() + "/meta":
			_, _ = io.WriteString(w, `{"id":"`+preview.String()+`","storageBucketId":"`+bucket.String()+`","displayName":"`+strings.Repeat("n", 20<<10)+`","externalID":"`+hash+`","mimeType":"text/plain","size":7}`) // a reply above the 16 KiB once cut
		case "GET /internal/blob/" + hash + "/content":
			if r.URL.RawQuery != "" {
				w.Header().Set("Content-Type", "image/jpeg") // a BMP's cached copy is a JPEG
			}
			_, _ = io.WriteString(w, map[string]string{"": "revised", "mime=image%2Fbmp&size=card": "scaled"}[r.URL.RawQuery])
		default:
			t.Errorf("unexpected file request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := server.Client()
	sent := &deadlines{next: client.Transport, left: map[string]time.Duration{}}
	client.Transport = sent
	files, err := NewPreviewFiles(Config{BaseURL: server.URL, Actor: actor, HTTPClient: client})
	require.NoError(t, err)
	id, err := files.CreatePreview(t.Context(), bucket, "text/plain", []byte(large))
	require.NoError(t, err)
	require.Equal(t, preview, id)
	require.NoError(t, files.ReplacePreview(t.Context(), id, "text/plain", []byte(large)))
	row, err := files.LookupPreviewAsset(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, bucket, row.BucketID)
	served, raw, err := files.ReadPreviewAsset(t.Context(), row.ContentHash, row.MIME, "", row.Size)
	require.NoError(t, err)
	require.Equal(t, []string{"text/plain", "revised"}, []string{served, string(raw)})
	require.True(t, replaced)
	served, raw, err = files.ReadPreviewAsset(t.Context(), row.ContentHash, "image/bmp", "card", 16<<20)
	require.NoError(t, err)
	require.Equal(t, []string{"image/jpeg", "scaled"}, []string{served, string(raw)}, "the size level's bytes as the file service serves them")
	_, _, err = files.ReadPreviewAsset(t.Context(), row.ContentHash, "image/bmp", "card", 3)
	require.ErrorIs(t, err, port.ErrPreviewFileTooLarge, "an answer above the read bound is told apart from a transport failure")
	for _, call := range []string{"POST /internal/file", "PUT /internal/file/" + preview.String() + "/content",
		"GET /internal/file/" + preview.String() + "/meta"} {
		require.InDelta(t, float64(30*time.Second), float64(sent.left[call]), float64(5*time.Second), "%s has its own 30 s deadline", call)
	}
	require.InDelta(t, float64(app.BlobObjectTimeout), float64(sent.left["GET /internal/blob/"+hash+"/content"]), float64(5*time.Second),
		"content reads take the File service's own bound on making a level")
}

// TestPreviewReadEndsWithItsCallerNotATimer reads a level through a client whose fixed timer
// has already run out, as a cold level outlives any such timer: the read still answers, and
// it stops when its caller's context ends.
func TestPreviewReadEndsWithItsCallerNotATimer(t *testing.T) {
	hash := strings.Repeat("b", 64)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("size") == "screen" {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, "scaled")
	}))
	defer server.Close()
	expired := server.Client()
	expired.Timeout = time.Nanosecond
	files, err := NewPreviewFiles(Config{BaseURL: server.URL, HTTPClient: expired})
	require.NoError(t, err)
	_, raw, err := files.ReadPreviewAsset(t.Context(), hash, "image/jpeg", "card", 16<<20)
	require.NoError(t, err, "the passed client's timer bounds no preview-file call")
	require.Equal(t, "scaled", string(raw))
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	_, _, err = files.ReadPreviewAsset(ctx, hash, "image/jpeg", "screen", 16<<20)
	require.ErrorIs(t, err, context.Canceled, "a waiting read stops with its caller")
}
