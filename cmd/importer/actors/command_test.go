package actors_test

import (
	"bytes"
	"flag"
	"io"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterCommandRequiresSourceTargetAndOutput(t *testing.T) {
	require.Error(t, actors.Command(t.Context(), []string{"-unknown"}, io.Discard, "", nil))
	require.ErrorContains(t, actors.Command(t.Context(), nil, io.Discard, "", nil), "KRATOS_DATABASE_URL is required")
}

func TestImporterHelpOmitsConfiguredKratosCredentials(t *testing.T) {
	stderr, err := os.CreateTemp(t.TempDir(), "usage")
	require.NoError(t, err)
	previous := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() {
		os.Stderr = previous
		require.NoError(t, stderr.Close())
	})

	kratosURL := (&url.URL{Scheme: "postgres", User: url.UserPassword("test", "fixture-password"), Host: "example.test", Path: "/kratos"}).String()
	require.ErrorIs(t, actors.Command(t.Context(), []string{"--help"}, io.Discard, kratosURL, nil), flag.ErrHelp)
	usage, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	require.Contains(t, string(usage), "-kratos-database")
	require.False(t, bytes.Contains(usage, []byte("fixture-password")), "usage includes the database password")
}
