package storage_test

import (
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

type countedBlobSource struct {
	app.BlobStorage
	opens atomic.Int64
}

type delayedBlobSource struct {
	app.BlobStorage
	started chan struct{}
	release chan struct{}
	opens   atomic.Int32
}

func (s *delayedBlobSource) Open(ctx context.Context, name string) (app.BlobReader, error) {
	if s.opens.Add(1) == 1 {
		close(s.started)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return s.BlobStorage.Open(ctx, name)
	}
}

func TestCacheFillSurvivesFirstReaderDisconnect(t *testing.T) {
	ctx := context.Background()
	primary, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	blob := storage.BlobForTest("shared")
	stage, err := primary.Stage(ctx)
	require.NoError(t, err)
	_, err = stage.Write([]byte("shared"))
	require.NoError(t, err)
	require.NoError(t, primary.Put(ctx, blob.Name, stage))
	require.NoError(t, stage.Discard())
	cache, err := storage.NewCache(ctx, t.TempDir(), 64, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
	require.NoError(t, err)
	source := &delayedBlobSource{BlobStorage: primary, started: make(chan struct{}), release: make(chan struct{})}
	leader, cancel := context.WithCancel(ctx)
	defer cancel()
	leaderResult := make(chan error, 1)
	go func() {
		r, err := cache.Open(leader, blob, []app.BlobStorage{source})
		if r != nil {
			_ = r.Close()
		}
		leaderResult <- err
	}()
	<-source.started
	followerResult := make(chan error, 1)
	go func() {
		r, err := cache.Open(ctx, blob, []app.BlobStorage{source})
		if err == nil {
			var data []byte
			data, err = io.ReadAll(r)
			_ = r.Close()
			if string(data) != "shared" {
				err = io.ErrUnexpectedEOF
			}
		}
		followerResult <- err
	}()
	cancel()
	require.ErrorIs(t, <-leaderResult, context.Canceled)
	close(source.release)
	require.NoError(t, <-followerResult)
	require.EqualValues(t, 1, source.opens.Load(), "disconnecting the first reader must not cancel or restart the shared fill")
}

func (s *countedBlobSource) Open(ctx context.Context, name string) (app.BlobReader, error) {
	s.opens.Add(1)
	return s.BlobStorage.Open(ctx, name)
}

func TestCacheSingleFillAndLRUEviction(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	source := &countedBlobSource{BlobStorage: store}
	cache, err := storage.NewCache(ctx, t.TempDir(), 8, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
	require.NoError(t, err)
	for _, data := range []string{"aaa", "bbbb", "ccccc"} {
		stage, stageErr := store.Stage(ctx)
		require.NoError(t, stageErr)
		_, stageErr = stage.Write([]byte(data))
		require.NoError(t, stageErr)
		require.NoError(t, store.Put(ctx, storage.BlobNameForTest(data), stage))
		require.NoError(t, stage.Discard())
	}
	read := func(data string) {
		t.Helper()
		r, readErr := cache.Open(ctx, storage.BlobForTest(data), []app.BlobStorage{source})
		if !assertNoError(t, readErr) {
			return
		}
		actual, readErr := io.ReadAll(r)
		assertNoError(t, readErr)
		assertNoError(t, r.Close())
		if string(actual) != data {
			t.Errorf("cached %q, want %q", actual, data)
		}
	}
	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		readers.Go(func() { <-start; read("aaa") })
	}
	close(start)
	readers.Wait()
	require.EqualValues(t, 1, source.opens.Load())
	read("bbbb")
	read("aaa")
	read("ccccc")
	read("aaa")
	require.EqualValues(t, 3, source.opens.Load())
	read("bbbb")
	require.EqualValues(t, 4, source.opens.Load())
}

func TestCacheRejectsCorruptSourceAndPersistedBytes(t *testing.T) {
	ctx := context.Background()
	blob := storage.BlobForTest("good")
	good, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	stage, err := good.Stage(ctx)
	require.NoError(t, err)
	_, err = stage.Write([]byte("good"))
	require.NoError(t, err)
	require.NoError(t, good.Put(ctx, blob.Name, stage))
	require.NoError(t, stage.Discard())
	badDirectory := t.TempDir()
	bad, err := storage.NewLocal(ctx, badDirectory)
	require.NoError(t, err)
	storage.WriteBlobForTest(t, badDirectory, blob.Name, []byte("bad!"))
	cacheDirectory := t.TempDir()
	ledger := storage.NewCacheLedgerForTest(blob)
	cache, err := storage.NewCache(ctx, cacheDirectory, 4, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	sources := []app.BlobStorage{bad, good}
	r, err := cache.Open(ctx, blob, sources)
	require.NoError(t, err)
	actual, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "good", string(actual))
	oversize, err := storage.NewCache(ctx, t.TempDir(), 1, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	r, err = oversize.Open(ctx, blob, sources)
	require.NoError(t, err)
	actual, err = io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "good", string(actual), "bypassing a small cache must still reject corrupt replicas")
	storage.WriteBlobForTest(t, cacheDirectory, blob.Name, []byte("bad!"))
	cache, err = storage.NewCache(ctx, cacheDirectory, 4, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	r, err = cache.Open(ctx, blob, sources)
	require.NoError(t, err)
	actual, err = io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "good", string(actual))
}

func TestCacheStartupPreservesAnotherWritersStage(t *testing.T) {
	ctx := context.Background()
	directory := t.TempDir()
	writer, err := storage.NewLocal(ctx, directory)
	require.NoError(t, err)
	stage, err := writer.Stage(ctx)
	require.NoError(t, err)
	defer func() { _ = stage.Discard() }()
	_, err = stage.Write([]byte("still uploading"))
	require.NoError(t, err)
	_, err = storage.NewCache(ctx, directory, 64, fixtureCachePolicy(), &storage.CacheLedgerForTest{})
	require.NoError(t, err)
	_, err = stage.Write([]byte(" completed"))
	require.NoError(t, err)
	name := storage.BlobNameForTest("still uploading completed")
	require.NoError(t, writer.Put(ctx, name, stage), "a second startup must not unlink the live stage")
	reader, err := writer.Open(ctx, name)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "still uploading completed", string(data))
}

func fixtureCachePolicy() app.FileCachePolicy {
	return app.FileCachePolicy{MaxResidence: time.Hour, ReconcileInterval: time.Minute}
}

func TestCacheReconcilesUnknownBlobsAndAgesDuringLedgerOutage(t *testing.T) {
	ctx := context.Background()
	source, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	stage, err := source.Stage(ctx)
	require.NoError(t, err)
	_, err = io.WriteString(stage, "cached content")
	require.NoError(t, err)
	blob := storage.BlobForTest("cached content")
	require.NoError(t, source.Put(ctx, blob.Name, stage))
	require.NoError(t, stage.Discard())
	sources := []app.BlobStorage{source}
	directory := t.TempDir()
	ledger := storage.NewCacheLedgerForTest(blob)
	cache, err := storage.NewCache(ctx, directory, 100, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	reader, err := cache.Open(ctx, blob, sources)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	cachedPath := storage.BlobFileForTest(directory, blob.Name)
	require.FileExists(t, cachedPath)
	require.NoError(t, cache.Reconcile(ctx))
	require.FileExists(t, cachedPath, "a live blob the ledger knows stays cached")
	delete(ledger.Blobs, blob.Name)
	require.NoError(t, cache.Reconcile(ctx))
	require.NoFileExists(t, cachedPath)
	// Recreate the on-disk cache to witness startup reconciliation independently.
	ledger.Blobs[blob.Name] = app.CachedFileBlob{Name: blob.Name, Hash: blob.Hash}
	reader, err = cache.Open(ctx, blob, sources)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	delete(ledger.Blobs, blob.Name)
	_, err = storage.NewCache(ctx, directory, 100, fixtureCachePolicy(), ledger)
	require.NoError(t, err)
	require.NoFileExists(t, cachedPath)
	// A ledger outage never prevents residence expiry from unlinking cached bytes.
	ledger.Blobs[blob.Name] = app.CachedFileBlob{Name: blob.Name, Hash: blob.Hash}
	policy := app.FileCachePolicy{MaxResidence: 100 * time.Millisecond, ReconcileInterval: time.Minute}
	cache, err = storage.NewCache(ctx, directory, 100, policy, ledger)
	require.NoError(t, err)
	reader, err = cache.Open(ctx, blob, sources)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	ledger.Err = io.ErrUnexpectedEOF
	require.Eventually(t, func() bool {
		require.ErrorIs(t, cache.Reconcile(ctx), io.ErrUnexpectedEOF)
		_, err := os.Stat(cachedPath)
		return os.IsNotExist(err)
	}, 2*time.Second, 10*time.Millisecond)
	reader, err = source.Open(ctx, blob.Name)
	require.NoError(t, err)
	actual, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "cached content", string(actual))
}
