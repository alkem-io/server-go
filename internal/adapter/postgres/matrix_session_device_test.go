package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/config"
)

func TestMatrixSessionPolicyUsesDeploymentConfig(t *testing.T) {
	t.Parallel()
	store := NewStore(&pgscope.Source{}, config.DefaultCorePolicy())
	ctx := t.Context()
	policy, err := store.MatrixSessionPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, 30, policy.MaxDevices)
	require.Equal(t, 72*time.Hour, policy.IdleWindow)

	deployment := config.DefaultCorePolicy()
	deployment.Matrix.Session.MaxDevices = 12
	deployment.Matrix.Session.DeviceIdle = time.Hour
	store = NewStore(&pgscope.Source{}, deployment)
	policy, err = store.MatrixSessionPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, 12, policy.MaxDevices)
	require.Equal(t, time.Hour, policy.IdleWindow)
}
