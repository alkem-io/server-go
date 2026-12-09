package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// BlobNameForTest is a valid blob name that is never the hex content hash of fixture bytes, so no test passes by mixing
// the two.
func BlobNameForTest(label string) string {
	sum := sha256.Sum256([]byte("blob-name:" + label))
	return hex.EncodeToString(sum[:])
}

// BlobForTest is data's blob: named by its label, verified by its content hash.
func BlobForTest(data string) app.Blob {
	return app.Blob{Name: BlobNameForTest(data), Hash: sha256.Sum256([]byte(data)), Size: int64(len(data))}
}

// BlobFileForTest is the specified location aa/bb/<name> under a local root, written out independently of BlobPath.
func BlobFileForTest(root, name string) string { return filepath.Join(root, name[:2], name[2:4], name) }

// WriteBlobForTest places bytes at the named blob's file, bypassing the adapter.
func WriteBlobForTest(t *testing.T, root, name string, data []byte) string {
	t.Helper()
	path := BlobFileForTest(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// CacheLedgerForTest answers CachedFileBlobs from Blobs by name and records each call's size; Err simulates a ledger outage.
type CacheLedgerForTest struct {
	Blobs   map[string]app.CachedFileBlob
	Err     error
	Batches []int
}

func NewCacheLedgerForTest(known ...app.Blob) *CacheLedgerForTest {
	ledger := &CacheLedgerForTest{Blobs: make(map[string]app.CachedFileBlob, len(known))}
	for _, blob := range known {
		ledger.Blobs[blob.Name] = app.CachedFileBlob{Name: blob.Name, Hash: blob.Hash}
	}
	return ledger
}

func (l *CacheLedgerForTest) CachedFileBlobs(_ context.Context, names []string) ([]app.CachedFileBlob, error) {
	l.Batches = append(l.Batches, len(names))
	known := make([]app.CachedFileBlob, 0, len(names))
	for _, name := range names {
		if blob, ok := l.Blobs[name]; ok {
			known = append(known, blob)
		}
	}
	return known, l.Err
}

// TestBlobLivesAtItsNamePathAndIsVerifiedByItsContentHash: a local target and the cache place a blob at aa/bb/<name>,
// never at its content hash; the content hash only verifies the bytes found there, so a corrupt cached file is refused
// on restart while a verified one is readmitted.
func TestBlobLivesAtItsNamePathAndIsVerifiedByItsContentHash(t *testing.T) {
	ctx := t.Context()
	data := "bytes named apart from their hash"
	blob := BlobForTest(data)
	hash := hex.EncodeToString(blob.Hash[:])
	require.NotEqual(t, hash, blob.Name)
	root := t.TempDir()
	target, err := NewLocal(ctx, root)
	require.NoError(t, err)
	stage, err := target.Stage(ctx)
	require.NoError(t, err)
	_, err = stage.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, target.Put(ctx, blob.Name, stage))
	require.NoError(t, stage.Discard())
	stored, err := os.ReadFile(filepath.Join(root, blob.Name[:2], blob.Name[2:4], blob.Name)) //nolint:gosec // private fixture root
	require.NoError(t, err)
	require.Equal(t, data, string(stored))
	require.NoFileExists(t, BlobFileForTest(root, hash), "the content hash never locates the bytes")
	reader, err := target.Open(ctx, blob.Name)
	require.NoError(t, err)
	read, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, data, string(read))

	cacheRoot := t.TempDir()
	ledger := NewCacheLedgerForTest(blob)
	cache, err := NewCache(ctx, cacheRoot, 64, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	fixtureCacheRead(t, cache, blob, data, []app.BlobStorage{target})
	cached := filepath.Join(cacheRoot, blob.Name[:2], blob.Name[2:4], blob.Name)
	require.FileExists(t, cached)
	require.NoFileExists(t, BlobFileForTest(cacheRoot, hash))
	absent, err := NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	cache, err = NewCache(ctx, cacheRoot, 64, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	fixtureCacheRead(t, cache, blob, data, []app.BlobStorage{absent})

	require.NoError(t, os.WriteFile(cached, []byte(strings.Repeat("X", len(data))), 0o600))
	cache, err = NewCache(ctx, cacheRoot, 64, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	require.NoFileExists(t, cached, "a same-size file failing the content hash is never readmitted")
	_, err = cache.Open(ctx, blob, []app.BlobStorage{absent})
	require.ErrorIs(t, err, app.ErrBlobMissing)
	corrupt := t.TempDir()
	corruptTarget, err := NewLocal(ctx, corrupt)
	require.NoError(t, err)
	WriteBlobForTest(t, corrupt, blob.Name, []byte(strings.Repeat("X", len(data))))
	_, err = cache.Open(ctx, blob, []app.BlobStorage{corruptTarget})
	require.ErrorContains(t, err, "hash or size mismatch", "a source's bytes at the name path are verified against the content hash")
	require.NoFileExists(t, cached)
}
