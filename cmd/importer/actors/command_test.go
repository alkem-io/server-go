package actors_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterCommandRequiresSourceTargetAndOutput(t *testing.T) {
	require.Error(t, actors.Command(t.Context(), []string{"-unknown"}, io.Discard, "", nil))
	require.ErrorContains(t, actors.Command(t.Context(), nil, io.Discard, "", nil), "KRATOS_DATABASE_URL is required")
}
