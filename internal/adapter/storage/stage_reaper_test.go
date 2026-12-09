package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStageReaperRemovesOnlyAgedCrashStages: a stage this process still holds is never removed, whatever its age; a leftover
// older than the retention is removed, a younger one and any non-stage file are kept.
func TestStageReaperRemovesOnlyAgedCrashStages(t *testing.T) {
	directory := t.TempDir()
	staging, reaper, err := OpenStages(t.Context(), directory)
	require.NoError(t, err)

	old := time.Now().Add(-25 * time.Hour)
	live, err := staging.Stage(t.Context())
	require.NoError(t, err)
	liveName := live.(*localStage).file.Name()
	require.NoError(t, os.Chtimes(liveName, old, old))
	plant := func(name string, age time.Duration) string {
		path := filepath.Join(directory, name)
		require.NoError(t, os.WriteFile(path, []byte("left by a crash"), 0o600))
		when := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(path, when, when))
		return path
	}
	crashed := plant(stagePrefix+"crashed", 25*time.Hour)
	recent := plant(stagePrefix+"recent", time.Hour)
	other := plant("not-a-stage", 48*time.Hour)

	removed, err := reaper.Reap(t.Context(), 24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.NoFileExists(t, crashed)
	for _, kept := range []string{liveName, recent, other} {
		require.FileExists(t, kept)
	}

	require.NoError(t, live.Discard())
	require.False(t, staging.live.has(filepath.Base(liveName)), "a discarded stage leaves the live record")
	removed, err = reaper.Reap(t.Context(), 24*time.Hour)
	require.NoError(t, err)
	require.Zero(t, removed)
}

// TestStageReaperFailsClosed: a cancelled pass removes nothing and says so; a stage that cannot be removed and a directory that
// vanished are reported failures, not an empty pass.
func TestStageReaperFailsClosed(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "stage")
	_, reaper, err := OpenStages(t.Context(), directory)
	require.NoError(t, err)
	crashed := filepath.Join(directory, stagePrefix+"crashed")
	require.NoError(t, os.WriteFile(crashed, []byte("left by a crash"), 0o600))
	old := time.Now().Add(-25 * time.Hour)
	require.NoError(t, os.Chtimes(crashed, old, old))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	removed, err := reaper.Reap(cancelled, 24*time.Hour)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, removed)
	require.FileExists(t, crashed)

	require.NoError(t, os.Chmod(directory, 0o500)) //nolint:gosec // the owner may still list and enter, never unlink
	removed, err = reaper.Reap(t.Context(), 24*time.Hour)
	require.NoError(t, os.Chmod(directory, 0o700)) //nolint:gosec // restored for the next case
	require.ErrorIs(t, err, os.ErrPermission, "a stage that cannot be removed is reported")
	require.Zero(t, removed)
	require.FileExists(t, crashed)

	require.NoError(t, os.RemoveAll(directory))
	_, err = reaper.Reap(t.Context(), 24*time.Hour)
	require.ErrorContains(t, err, "list stages")
}
