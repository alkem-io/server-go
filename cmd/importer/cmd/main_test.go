package main

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunDispatchesSubcommands(t *testing.T) {
	require.ErrorContains(t, run(t.Context(), nil, io.Discard), "usage: importer import")
	require.ErrorContains(t, run(t.Context(), []string{"import"}, io.Discard), "is required")
	require.ErrorContains(t, run(t.Context(), []string{"unknown"}, io.Discard), `unknown subcommand "unknown"`)
}
