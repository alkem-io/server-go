package storage

import (
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestS3UploadRequiresVerifiedSourceEOF(t *testing.T) {
	for name, damaged := range map[string]string{
		"corrupt":   "wrong",
		"truncated": "by",
		"empty":     "",
		"extended":  "bytes trailing",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			directory := t.TempDir()
			local, err := NewLocal(ctx, directory)
			require.NoError(t, err)
			fixture := &s3Fixture{bucketStatus: http.StatusOK, objectStatus: http.StatusOK, deleteStatus: http.StatusNoContent}
			server := httptest.NewServer(fixture)
			t.Cleanup(server.Close)
			sink, err := NewS3(ctx, server.URL, "objects", fixtureS3Credential(), local)
			require.NoError(t, err)
			name := BlobNameForTest("content")
			stage, err := sink.Stage(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, stage.Discard()) })
			_, err = io.WriteString(stage, "bytes")
			require.NoError(t, err)
			paths, err := filepath.Glob(filepath.Join(directory, ".stage-*"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			require.NoError(t, os.WriteFile(paths[0], []byte(damaged), 0o600))
			require.Error(t, sink.Put(ctx, name, stage), "changed source bytes must never complete a multipart publication")
			fixture.mu.Lock()
			completed, singles := fixture.completes, fixture.singles
			fixture.mu.Unlock()
			require.Zero(t, completed)
			require.Zero(t, singles)
			require.NoError(t, os.WriteFile(paths[0], []byte("bytes"), 0o600))
			require.NoError(t, sink.Put(ctx, name, stage), "repairing the source permits a new verified attempt")
			fixture.mu.Lock()
			completed = fixture.completes
			fixture.mu.Unlock()
			require.Equal(t, 1, completed)
		})
	}
}

func TestS3ReadsVerifyStoredBytes(t *testing.T) {
	for name, body := range map[string]string{"valid": "bytes", "corrupt": "wrong", "truncated": "by"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/objects/" || r.URL.Path == "/objects" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
				w.Header().Set("ETag", `"opaque"`)
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, body)
				}
			}))
			t.Cleanup(server.Close)
			local, err := NewLocal(ctx, t.TempDir())
			require.NoError(t, err)
			sink, err := NewS3(ctx, server.URL, "objects", fixtureS3Credential(), local)
			require.NoError(t, err)
			reader, err := sink.Open(ctx, BlobNameForTest("content"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			actual, err := io.ReadAll(app.NewVerifiedFileReader(reader, sha256.Sum256([]byte("bytes")), 5))
			if name == "valid" {
				require.NoError(t, err)
				require.Equal(t, "bytes", string(actual))
			} else {
				require.Error(t, err, "successful S3 metadata reads do not certify stored content integrity")
			}
		})
	}
}
