package storage_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

func stagedOn(t *testing.T, target *storage.Local, data string) app.StagedBlob {
	t.Helper()
	stage, err := target.Stage(t.Context())
	require.NoError(t, err)
	_, err = io.WriteString(stage, data)
	require.NoError(t, err)
	return stage
}

// TestLocalCleansItsRoot is parity-targets B24: a root given with a trailing separator or a dot segment is cleaned, so a stage
// created in it is published by link instead of being copied into a new stage of the same directory without end.
func TestLocalCleansItsRoot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	for _, open := range map[string]func() (*storage.Local, error){
		"new":  func() (*storage.Local, error) { return storage.NewLocal(ctx, root+string(filepath.Separator)) },
		"open": func() (*storage.Local, error) { return storage.OpenLocal(ctx, filepath.Join(root, ".")+"/./") },
	} {
		target, err := open()
		require.NoError(t, err)
		blob := storage.BlobForTest("cleaned root " + root)
		stage := stagedOn(t, target, "cleaned root "+root)
		require.NoError(t, target.Put(ctx, blob.Name, stage))
		require.NoError(t, stage.Discard())
		require.FileExists(t, storage.BlobFileForTest(root, blob.Name))
	}
}

// TestLocalNeverReadsADetachedRootAsErased is parity-targets B2 (file-replication-service confirmRoot): once a target's root is
// gone, deleting a blob is a target failure, never "already erased", and a put never recreates the root.
func TestLocalNeverReadsADetachedRootAsErased(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "mount")
	require.NoError(t, os.Mkdir(root, 0o750))
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	staging, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := storage.BlobForTest("on a detachable mount")
	stage := stagedOn(t, staging, "on a detachable mount")
	defer func() { require.NoError(t, stage.Discard()) }()
	require.NoError(t, target.Put(ctx, blob.Name, stage))
	require.NoError(t, target.Delete(ctx, storage.BlobNameForTest("never stored")), "a missing blob under a present root is success")

	require.NoError(t, os.RemoveAll(root))
	err = target.Delete(ctx, blob.Name)
	require.ErrorContains(t, err, "storage target unavailable")
	require.NotErrorIs(t, err, os.ErrNotExist, "a detached mount is never read as an erased blob")
	err = target.Put(ctx, blob.Name, stage)
	require.ErrorContains(t, err, "storage target unavailable")
	require.NoDirExists(t, root, "a put never creates its target's root")
	require.NoError(t, os.WriteFile(root, nil, 0o600))
	err = target.Delete(ctx, blob.Name)
	require.Error(t, err, "a root replaced by a file is a target failure")
	require.NotErrorIs(t, err, os.ErrNotExist)
}

// TestLocalPutDropsTheStageNameRightAfterTheLink is parity-targets B14: once a stage of the target's own directory is linked to
// the blob's name, the stage's name is gone, so a crash before Discard leaves no second name for a purge to miss; the stage
// still reads its bytes and discards cleanly.
func TestLocalPutDropsTheStageNameRightAfterTheLink(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	blob := storage.BlobForTest("linked then unnamed")
	stage := stagedOn(t, target, "linked then unnamed")
	require.NoError(t, target.Put(ctx, blob.Name, stage))
	stages, err := filepath.Glob(filepath.Join(root, ".stage-*"))
	require.NoError(t, err)
	require.Empty(t, stages, "the stage name is removed right after the link")
	reader, err := stage.Open(ctx)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "linked then unnamed", string(data))
	require.NoError(t, stage.Discard())
	require.FileExists(t, storage.BlobFileForTest(root, blob.Name))
}

type deadlineSource struct {
	app.BlobStorage
	remaining time.Duration
}

func (s *deadlineSource) Open(ctx context.Context, name string) (app.BlobReader, error) {
	if deadline, ok := ctx.Deadline(); ok {
		s.remaining = time.Until(deadline)
	}
	return s.BlobStorage.Open(ctx, name)
}

// TestCacheFillIsBoundedByThePerObjectDeadline is parity-targets E6: a cache fill is bounded by the legacy per-object deadline,
// not an invented 30-second ceiling.
func TestCacheFillIsBoundedByThePerObjectDeadline(t *testing.T) {
	ctx := t.Context()
	origin, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := storage.BlobForTest("a slow origin")
	stage := stagedOn(t, origin, "a slow origin")
	require.NoError(t, origin.Put(ctx, blob.Name, stage))
	require.NoError(t, stage.Discard())
	cache, err := storage.NewCache(ctx, t.TempDir(), 100, fixtureCachePolicy(), storage.NewCacheLedgerForTest(blob))
	require.NoError(t, err)
	source := &deadlineSource{BlobStorage: origin}
	reader, err := cache.Open(ctx, blob, []app.BlobStorage{source})
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Greater(t, source.remaining, app.BlobObjectTimeout-time.Minute)
}

// TestCacheAsksTheLedgerInBatches is parity-targets E9: restore and reconcile ask about the cached names a thousand at a time.
func TestCacheAsksTheLedgerInBatches(t *testing.T) {
	ctx := t.Context()
	directory := t.TempDir()
	ledger := storage.NewCacheLedgerForTest()
	for i := range 1001 {
		data := fmt.Sprintf("entry %d", i)
		blob := storage.BlobForTest(data)
		storage.WriteBlobForTest(t, directory, blob.Name, []byte(data))
		ledger.Blobs[blob.Name] = app.CachedFileBlob{Name: blob.Name, Hash: blob.Hash}
	}
	cache, err := storage.NewCache(ctx, directory, 1<<20, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	require.Equal(t, []int{1000, 1, 1000, 1}, ledger.Batches, "the restore's lookups, then the start-up reconcile's")
	ledger.Batches = nil
	require.NoError(t, cache.Reconcile(ctx))
	require.Equal(t, []int{1000, 1}, ledger.Batches)
	ledger.Err = fmt.Errorf("ledger down")
	require.ErrorContains(t, cache.Reconcile(ctx), "ledger down")
}
