package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Cancellation is surfaced to the caller: a stopped pass must never look like
// a completed maintenance round (startup/shutdown report success only on nil).
func TestSweeperRunReportsCanceledContext(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(sweeperServiceContext(t, pool))
	cancel()
	err := NewSweeper(NewStore(pgscope.New(pool), config.DefaultCorePolicy()), zap.NewNop()).Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
