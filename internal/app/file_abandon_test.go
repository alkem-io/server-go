package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// TestRunAbandonableFreesTheCallerFromAWedgedCall is parity-replication B4: a call that ignores cancellation is abandoned when
// the context ends, a panic becomes the caller's value, and a finished call returns its own result.
func TestRunAbandonableFreesTheCallerFromAWedgedCall(t *testing.T) {
	wedged := make(chan struct{})
	defer close(wedged)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := app.RunAbandonable(ctx, func(context.Context) error { <-wedged; return nil },
		func(ctx context.Context) error { return ctx.Err() }, func(any) error { return errors.New("panicked") })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(started), time.Second, "the caller is freed at cancellation")

	recovered := app.RunAbandonable(t.Context(), func(context.Context) string { panic("wedged mount") },
		func(context.Context) string { return "cancelled" }, func(r any) string { return "recovered " + r.(string) })
	require.Equal(t, "recovered wedged mount", recovered)
	require.Equal(t, 7, app.RunAbandonable(t.Context(), func(context.Context) int { return 7 }, func(context.Context) int { return 0 }, func(any) int { return -1 }))
}
