package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/storage"
)

func testStaging(t *testing.T) *storage.Local {
	t.Helper()
	staging, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	return staging
}

type countingReaper struct {
	calls atomic.Int32
	grace atomic.Int64
	err   error
}

func (r *countingReaper) Reap(_ context.Context, grace time.Duration) (int, error) {
	r.calls.Add(1)
	r.grace.Store(int64(grace))
	return 1, r.err
}

// TestReapStagesFollowsTheDeclaration: the seeded "disabled" runs no reaper, an unknown value is refused, "after_grace" reaps
// at once and then on every tick with the platform's staging grace as the retention, and a failed pass is logged, never fatal.
func TestReapStagesFollowsTheDeclaration(t *testing.T) {
	disabled := &countingReaper{}
	require.NoError(t, reapStages(t.Context(), disabled, 24*time.Hour, "disabled", time.Millisecond, zap.NewNop()))
	time.Sleep(20 * time.Millisecond)
	require.Zero(t, disabled.calls.Load(), "the seeded disabled declaration runs no reaper")

	require.ErrorContains(t, reapStages(t.Context(), &countingReaper{}, time.Hour, "sometimes", time.Second, zap.NewNop()),
		"unknown file_processing.stage_cleanup")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	enabled := &countingReaper{}
	require.NoError(t, reapStages(ctx, enabled, 24*time.Hour, stageCleanupAfterGrace, time.Millisecond, zap.NewNop()))
	require.Eventually(t, func() bool { return enabled.calls.Load() >= 2 }, time.Second, time.Millisecond, "an immediate pass, then the tick")
	require.Equal(t, int64(24*time.Hour), enabled.grace.Load(), "the platform's staging grace is the retention")

	core, logs := observer.New(zap.ErrorLevel)
	failing := &countingReaper{err: errors.New("stage unreadable")}
	require.NoError(t, reapStages(ctx, failing, time.Hour, stageCleanupAfterGrace, time.Millisecond, zap.New(core)))
	require.Eventually(t, func() bool { return failing.calls.Load() >= 2 }, time.Second, time.Millisecond, "a failed pass keeps the tick")
	require.NotZero(t, logs.FilterMessage("crash-stage reaping failed").Len())
}

// TestRunReapsCrashStagesOnlyWhenDeclared is the witness through the running container with the declaration in the test
// database: a crash stage older than 24 h in the claimed staging directory is removed with after_grace and kept with disabled;
// an unknown declaration stops the container before it serves.
func TestRunReapsCrashStagesOnlyWhenDeclared(t *testing.T) {
	for _, declared := range []string{"disabled", stageCleanupAfterGrace, "sometimes"} {
		t.Run(declared, func(t *testing.T) {
			pool := testkitPool(t)
			_, err := pool.Exec(t.Context(), `UPDATE entity_type_config SET options=jsonb_set(options,'{file_processing,stage_cleanup}',to_jsonb($1::text))
 WHERE entity_type='platform'`, declared)
			require.NoError(t, err)
			cache := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(cache, "stage"), 0o750))
			crashed := filepath.Join(cache, "stage", ".stage-crashed")
			require.NoError(t, os.WriteFile(crashed, []byte("left by a crash"), 0o600))
			old := time.Now().Add(-25 * time.Hour)
			require.NoError(t, os.Chtimes(crashed, old, old))
			if declared == "sometimes" {
				fileContainerEnv(t, pool, t.TempDir(), cache)
				require.ErrorContains(t, run(t.Context(), zap.NewNop()), "unknown file_processing.stage_cleanup")
				require.FileExists(t, crashed)
				return
			}
			startFileContainerAt(t, pool, t.TempDir(), cache)
			if declared == "disabled" {
				time.Sleep(200 * time.Millisecond)
				require.FileExists(t, crashed)
				return
			}
			require.Eventually(t, func() bool { _, err := os.Stat(crashed); return os.IsNotExist(err) }, 5*time.Second, 20*time.Millisecond)
		})
	}
}
