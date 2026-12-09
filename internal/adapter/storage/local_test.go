package storage_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

func TestLocalPublishesCompleteImmutableBlobAndReplicates(t *testing.T) {
	ctx := context.Background()
	directory := t.TempDir()
	primary, err := storage.NewLocal(ctx, directory)
	require.NoError(t, err)
	replica, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	data := []byte("processed bytes, shared across buckets")
	name := storage.BlobNameForTest(string(data))
	_, err = primary.Open(ctx, name)
	require.ErrorIs(t, err, os.ErrNotExist)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			stage, stageErr := primary.Stage(ctx)
			if !assertNoError(t, stageErr) {
				return
			}
			defer func() { _ = stage.Discard() }()
			_, stageErr = stage.Write(data)
			if !assertNoError(t, stageErr) {
				return
			}
			assertNoError(t, primary.Put(ctx, name, stage))
			_, stageErr = stage.Write([]byte("must not change published bytes"))
			if !errors.Is(stageErr, os.ErrClosed) {
				t.Errorf("write after publication = %v", stageErr)
			}
			assertNoError(t, replica.Put(ctx, name, stage))
		})
	}
	group.Wait()
	for _, target := range []*storage.Local{primary, replica} {
		r, openErr := target.Open(ctx, name)
		require.NoError(t, openErr)
		actual, readErr := io.ReadAll(r)
		require.NoError(t, readErr)
		require.Equal(t, data, actual)
		require.NoError(t, r.Close())
		require.NoError(t, target.Delete(ctx, name))
		require.NoError(t, target.Delete(ctx, name))
	}
	require.NoFileExists(t, storage.BlobFileForTest(directory, name))
	require.Empty(t, stages(t, directory))
}

func TestLocalCancellationDiscardsUnpublishedStage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	directory := t.TempDir()
	target, err := storage.NewLocal(ctx, directory)
	require.NoError(t, err)
	stage, err := target.Stage(ctx)
	require.NoError(t, err)
	_, err = stage.Write([]byte("partial"))
	require.NoError(t, err)
	cancel()
	_, err = stage.Write([]byte("cancelled"))
	require.ErrorIs(t, err, app.ErrStageCanceled)
	require.ErrorIs(t, target.Put(ctx, storage.BlobNameForTest("partial"), stage), context.Canceled)
	require.NoError(t, stage.Discard())
	require.NoError(t, stage.Discard())
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestLocalRefusesCorruptedExistingBlob(t *testing.T) {
	ctx := context.Background()
	directory := t.TempDir()
	target, err := storage.NewLocal(ctx, directory)
	require.NoError(t, err)
	stage, err := target.Stage(ctx)
	require.NoError(t, err)
	defer func() { _ = stage.Discard() }()
	_, err = stage.Write([]byte("expected immutable bytes"))
	require.NoError(t, err)
	name := storage.BlobNameForTest("expected immutable bytes")
	storage.WriteBlobForTest(t, directory, name, []byte("corrupted"))
	require.ErrorContains(t, target.Put(ctx, name, stage), "hash or size mismatch")
}

func assertNoError(t *testing.T, err error) bool {
	t.Helper()
	if err != nil {
		t.Error(err)
		return false
	}
	return true
}

func TestLocalDeleteSurfacesTargetFailure(t *testing.T) {
	ctx := context.Background()
	directory := t.TempDir()
	target, err := storage.NewLocal(ctx, directory)
	require.NoError(t, err)
	name := storage.BlobNameForTest("erasure target")
	blocked := storage.BlobFileForTest(directory, name)
	require.NoError(t, os.MkdirAll(blocked, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(blocked, "unexpected"), []byte("present"), 0o600))
	require.Error(t, target.Delete(ctx, name), "target failure must not become successful erasure")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, target.Delete(cancelled, name), context.Canceled)
}

func TestLocalRejectsInvalidBlobNames(t *testing.T) {
	ctx := context.Background()
	target, err := storage.NewLocal(ctx, t.TempDir())
	require.NoError(t, err)
	stage, err := target.Stage(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, stage.Discard()) }()
	_, err = io.WriteString(stage, "bytes")
	require.NoError(t, err)
	name := storage.BlobNameForTest("opaque")
	for _, invalid := range []string{"", ".", "../outside", "/absolute", "nested/../../outside", "windows\\escape", "opaque/non-hash-key", strings.ToUpper(name), name[:63], name + "0"} {
		t.Run(invalid, func(t *testing.T) {
			require.Error(t, target.Put(ctx, invalid, stage))
			reader, err := target.Open(ctx, invalid)
			require.Nil(t, reader)
			require.Error(t, err)
			require.Error(t, target.Delete(ctx, invalid))
		})
	}
	require.NoError(t, target.Put(ctx, name, stage))
	reader, err := target.Open(ctx, name)
	require.NoError(t, err)
	actual, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "bytes", string(actual))
	require.NoError(t, target.Delete(ctx, name))
}

// TestLocalWriteProbeProvesTheTargetWritable is parity-replication C10 for fs targets: a writable directory passes and keeps
// nothing; a read-only one and a cancelled start-up are refused.
func TestLocalWriteProbeProvesTheTargetWritable(t *testing.T) {
	directory := t.TempDir()
	target, err := storage.OpenLocal(t.Context(), directory)
	require.NoError(t, err)
	require.NoError(t, target.WriteProbe(t.Context()))
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries, "the probe file is removed")

	require.NoError(t, os.Chmod(directory, 0o500))                    //nolint:gosec // a mounted read-only volume
	defer func() { require.NoError(t, os.Chmod(directory, 0o700)) }() //nolint:gosec // restored for TempDir removal
	require.ErrorContains(t, target.WriteProbe(t.Context()), "is not writable")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, target.WriteProbe(cancelled), context.Canceled)
}
