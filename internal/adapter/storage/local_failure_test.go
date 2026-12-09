package storage_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func TestF2C5LocalRefusesUnavailableAndChangedStages(t *testing.T) {
	ctx := t.Context()
	for _, name := range []string{"discarded", "removed", "changed bytes", "destination missing", "destination parent blocked", "object is directory", "missing existing object"} {
		t.Run(name, func(t *testing.T) {
			sourceDirectory, destinationDirectory := t.TempDir(), t.TempDir()
			source, err := storage.NewLocal(ctx, sourceDirectory)
			require.NoError(t, err)
			destination, err := storage.NewLocal(ctx, destinationDirectory)
			require.NoError(t, err)
			stage, err := source.Stage(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = stage.Discard() })
			_, err = io.WriteString(stage, "verified stage bytes")
			require.NoError(t, err)
			entries, err := filepath.Glob(filepath.Join(sourceDirectory, ".stage-*"))
			require.NoError(t, err)
			require.Len(t, entries, 1)
			blobName := storage.BlobNameForTest("verified stage bytes")
			object := storage.BlobFileForTest(destinationDirectory, blobName)
			switch name {
			case "discarded":
				require.NoError(t, stage.Discard())
				_, err := stage.Open(ctx)
				require.ErrorIs(t, err, os.ErrClosed)
				require.ErrorIs(t, source.Put(ctx, blobName, stage), os.ErrClosed)
			case "removed":
				require.NoError(t, os.Remove(entries[0]))
			case "changed bytes":
				require.NoError(t, os.WriteFile(entries[0], []byte("tampered after staging"), 0o600))
			case "destination missing":
				require.NoError(t, os.Remove(destinationDirectory))
			case "destination parent blocked":
				require.NoError(t, os.WriteFile(filepath.Join(destinationDirectory, blobName[:2]), []byte("not a directory"), 0o600))
			case "object is directory":
				require.NoError(t, os.MkdirAll(object, 0o700))
			case "missing existing object":
				require.NoError(t, os.MkdirAll(filepath.Dir(object), 0o700))
				require.NoError(t, os.Symlink(filepath.Join(destinationDirectory, "missing"), object))
			}
			err = destination.Put(ctx, blobName, stage)
			require.Error(t, err, "an unavailable or changed stage must not publish successfully")
			if name == "changed bytes" {
				require.ErrorContains(t, err, "hash or size mismatch")
			}
			if name != "object is directory" {
				_, err = os.Stat(object)
				require.Error(t, err)
			}
			leaked, err := filepath.Glob(filepath.Join(destinationDirectory, ".stage-*"))
			require.NoError(t, err)
			require.Empty(t, leaked)
		})
	}
}

func TestF2C5LocalCanceledOperationsAndInvalidRoot(t *testing.T) {
	ctx := t.Context()
	directory := t.TempDir()
	target, err := storage.NewLocal(ctx, directory)
	require.NoError(t, err)
	stage, err := target.Stage(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	_, err = io.WriteString(stage, "not installed")
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = storage.NewLocal(canceled, filepath.Join(directory, "absent"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = target.Stage(canceled)
	require.ErrorIs(t, err, context.Canceled)
	_, err = target.Open(canceled, storage.BlobNameForTest("absent"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = stage.Open(canceled)
	require.ErrorIs(t, err, context.Canceled)
	_, err = storage.NewLocal(ctx, "")
	require.ErrorContains(t, err, "empty")
	blocker := filepath.Join(directory, "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	_, err = storage.NewLocal(ctx, filepath.Join(blocker, "child"))
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(directory, "absent"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
