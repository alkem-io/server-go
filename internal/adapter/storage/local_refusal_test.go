package storage

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalRequiresReadablePublicationDirectoryBeforeAcknowledgement(t *testing.T) {
	directory := t.TempDir()
	target, err := NewLocal(t.Context(), directory)
	require.NoError(t, err)
	stage, err := target.Stage(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	_, err = io.WriteString(stage, "complete immutable bytes")
	require.NoError(t, err)
	name := BlobNameForTest("complete immutable bytes")
	shard := filepath.Dir(BlobFileForTest(directory, name))
	require.NoError(t, os.MkdirAll(shard, 0o700))
	fixtureDirectoryMode(t, shard, 0o300)
	err = target.Put(t.Context(), name, stage)
	require.ErrorIs(t, err, os.ErrPermission, "a successful link alone cannot acknowledge durable publication")
	fixtureRestoreDirectory(t, shard)
	reader, err := target.Open(t.Context(), name)
	require.NoError(t, err)
	actual, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "complete immutable bytes", string(actual))
	require.NoError(t, target.Put(t.Context(), name, stage), "permission repair permits verification and directory sync without changing immutable bytes")
}

func TestLocalRefusesAStageUnlinkedBeforePublication(t *testing.T) {
	directory := t.TempDir()
	target, err := NewLocal(t.Context(), directory)
	require.NoError(t, err)
	stage, err := target.Stage(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stage.Discard()) })
	_, err = io.WriteString(stage, "verified but externally removed")
	require.NoError(t, err)
	stages, err := filepath.Glob(filepath.Join(directory, ".stage-*"))
	require.NoError(t, err)
	require.Len(t, stages, 1)
	require.NoError(t, os.Remove(stages[0]))
	name := BlobNameForTest("verified but externally removed")
	require.ErrorIs(t, target.Put(t.Context(), name, stage), os.ErrNotExist)
	_, err = target.Open(t.Context(), name)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorIs(t, stage.Discard(), os.ErrNotExist)
}
