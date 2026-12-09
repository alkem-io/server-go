package storage_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

// TestCacheServesAboveLimitBytesOnlyFromTheVerifiedStage: a blob larger than the cache limit is verified once into a stage
// and served from it; bytes changed on the source after verification never reach the reader, GET and Range read the same
// verified snapshot, and the stage is removed on close (never forward unverified bytes).
func TestCacheServesAboveLimitBytesOnlyFromTheVerifiedStage(t *testing.T) {
	ctx := context.Background()
	content := []byte("verified legacy bytes")
	blob := storage.BlobForTest(string(content))
	sourceDirectory := t.TempDir()
	source, err := storage.NewLocal(ctx, sourceDirectory)
	require.NoError(t, err)
	stored := storage.WriteBlobForTest(t, sourceDirectory, blob.Name, content)
	cacheDirectory := t.TempDir()
	cache, err := storage.NewCache(ctx, cacheDirectory, 4, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
	require.NoError(t, err)

	reader, err := cache.Open(ctx, blob, []app.BlobStorage{source})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(stored, []byte(strings.Repeat("X", len(content))), 0o600))
	for _, header := range []string{"", "bytes=9-14"} {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/files/x", nil)
		if header != "" {
			request.Header.Set("Range", header)
		}
		response := httptest.NewRecorder()
		http.ServeContent(response, request, "", time.Time{}, reader)
		if header == "" {
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, string(content), response.Body.String(), "the source changed after verification")
		} else {
			require.Equal(t, http.StatusPartialContent, response.Code)
			require.Equal(t, "legacy", response.Body.String())
		}
	}
	require.NoError(t, reader.Close())
	require.Empty(t, stages(t, cacheDirectory), "the verified stage is removed on close")

	_, err = cache.Open(ctx, blob, []app.BlobStorage{source})
	require.Error(t, err, "a source that no longer matches its content hash is never served")
	require.NotErrorIs(t, err, app.ErrBlobMissing)
	require.Empty(t, stages(t, cacheDirectory), "a failed verification leaves no stage")
}

// TestCacheServesVerifiedBytesWhenTheEntryCannotStay: a fill whose entry expires as it lands is served from a verified
// stage, never by re-reading the source; an unwritable stage is a storage failure, never a missing blob.
func TestCacheServesVerifiedBytesWhenTheEntryCannotStay(t *testing.T) {
	ctx := context.Background()
	content := []byte("short-lived")
	blob := storage.BlobForTest(string(content))
	sourceDirectory := t.TempDir()
	source, err := storage.NewLocal(ctx, sourceDirectory)
	require.NoError(t, err)
	storage.WriteBlobForTest(t, sourceDirectory, blob.Name, content)
	sources := []app.BlobStorage{source}
	expiring, err := storage.NewCache(ctx, t.TempDir(), 64, app.FileCachePolicy{MaxResidence: time.Nanosecond, ReconcileInterval: time.Minute}, &storage.CacheLedgerForTest{})
	require.NoError(t, err)
	reader, err := expiring.Open(ctx, blob, sources)
	require.NoError(t, err)
	served, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, content, served)

	cacheDirectory := t.TempDir()
	cache, err := storage.NewCache(ctx, cacheDirectory, 1, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(cacheDirectory))
	_, err = cache.Open(ctx, blob, sources)
	require.Error(t, err, "bytes are never served without a verified stage")
	require.NotErrorIs(t, err, app.ErrBlobMissing)
}

// TestLocalReachableNamesAGoneOrReplacedDirectory: readiness reports a target whose directory vanished or became a file.
func TestLocalReachableNamesAGoneOrReplacedDirectory(t *testing.T) {
	directory := t.TempDir()
	target, err := storage.NewLocal(context.Background(), directory)
	require.NoError(t, err)
	require.NoError(t, target.Reachable(t.Context()))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, target.Reachable(canceled), context.Canceled)
	require.NoError(t, os.Remove(directory))
	require.ErrorIs(t, target.Reachable(t.Context()), os.ErrNotExist)
	require.NoError(t, os.WriteFile(directory, []byte("not a directory"), 0o600))
	require.ErrorContains(t, target.Reachable(t.Context()), "not a directory")
}

// TestCacheNamesAMissingBlobOnlyWhenEverySourceSaysAbsent: ErrBlobMissing (served as 404) needs every read source to answer
// that the object is absent; a corrupt source among them, or no present replica to read, is a storage failure.
func TestCacheNamesAMissingBlobOnlyWhenEverySourceSaysAbsent(t *testing.T) {
	ctx := context.Background()
	blob := storage.BlobForTest("four")
	empty, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	corruptDirectory := t.TempDir()
	corrupt, err := storage.NewLocal(ctx, corruptDirectory)
	require.NoError(t, err)
	storage.WriteBlobForTest(t, corruptDirectory, blob.Name, []byte("bad!"))
	for _, limit := range []int64{64, 1} {
		cache, err := storage.NewCache(ctx, t.TempDir(), limit, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
		require.NoError(t, err)
		open := func(sources ...app.BlobStorage) error {
			r, err := cache.Open(ctx, blob, sources)
			if err == nil {
				_ = r.Close()
			}
			return err
		}
		require.ErrorIs(t, open(empty, empty), app.ErrBlobMissing, "limit %d", limit)
		mixed := open(empty, corrupt)
		require.Error(t, mixed)
		require.False(t, errors.Is(mixed, app.ErrBlobMissing), "limit %d: a corrupt source is a storage failure", limit)
		none := open()
		require.Error(t, none)
		require.False(t, errors.Is(none, app.ErrBlobMissing), "limit %d: no read attempted proves no absence", limit)
	}
}

func stages(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".stage-") {
			names = append(names, entry.Name())
		}
	}
	return names
}

// TestLocalTellsAMissingObjectFromALostTarget: with the root present an absent object is ENOENT (served 404); once the
// configured root is gone the read is a target failure and the cache never names the blob missing (parity-targets B2).
// A serving start opens a target without creating it.
func TestLocalTellsAMissingObjectFromALostTarget(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	blob := storage.BlobForTest("gone")
	_, err = target.Open(ctx, blob.Name)
	require.ErrorIs(t, err, os.ErrNotExist, "an absent object under a present root")
	cache, err := storage.NewCache(ctx, t.TempDir(), 64, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
	require.NoError(t, err)
	_, err = cache.Open(ctx, blob, []app.BlobStorage{target})
	require.ErrorIs(t, err, app.ErrBlobMissing)

	require.NoError(t, os.Remove(root))
	_, err = target.Open(ctx, blob.Name)
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrNotExist, "a vanished root is not an absent object")
	require.ErrorContains(t, err, "storage target unavailable")
	_, err = cache.Open(ctx, blob, []app.BlobStorage{target})
	require.Error(t, err)
	require.NotErrorIs(t, err, app.ErrBlobMissing)

	_, err = storage.OpenLocal(ctx, root)
	require.ErrorIs(t, err, os.ErrNotExist, "a missing root is refused, never created")
	_, statErr := os.Stat(root)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	require.NoError(t, os.WriteFile(root, []byte("a file"), 0o600))
	_, err = storage.OpenLocal(ctx, root)
	require.ErrorContains(t, err, "not a directory")
	_, err = storage.OpenLocal(ctx, "")
	require.Error(t, err)
}
