package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestImporterCoverageActorsRejectsInvalidPersonaKeyFiles(t *testing.T) {
	f := newImportFixture(t, "Coverage actor")
	f.bindDSNs(t)
	legacy := filepath.Join(f.dir, "legacy.key")
	output, err := f.run(t, "--legacy-encryption-key-file", legacy)
	requireActorImportAbort(t, f, output, err, "--legacy-encryption-key-file")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(legacy, []byte("short"), 0o600))
	output, err = f.run(t, "--legacy-encryption-key-file", legacy)
	requireActorImportAbort(t, f, output, err, "must contain exactly 32 raw bytes")
}
