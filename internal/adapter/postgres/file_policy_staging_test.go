package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestFilePolicyLoadsTypedStagingDeclaration(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	var data RegistryData
	require.NoError(t, loadFilePolicy(t.Context(), source.Unbound(), &data))
	require.Equal(t, 24*time.Hour, data.FileStagingGrace)
	require.NotEmpty(t, data.FileProcessing.NormalizeImageMIMEs)
}
