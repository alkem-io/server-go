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
	legacy, target := filepath.Join(f.dir, "legacy.key"), filepath.Join(f.dir, "target.keys")
	output, err := f.run(t, "--legacy-encryption-key-file", legacy)
	requireActorImportAbort(t, f, output, err, "--legacy-encryption-key-file")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(legacy, []byte("short"), 0o600))
	output, err = f.run(t, "--legacy-encryption-key-file", legacy)
	requireActorImportAbort(t, f, output, err, "must contain exactly 32 raw bytes")

	t.Setenv("SECRETBOX_ACTIVE_VERSION", "1")
	require.NoError(t, os.WriteFile(target, []byte(`{"1":"malformed-fixture-key"}`), 0o600))
	output, err = f.run(t, "--target-secretbox-key-file", target)
	requireActorImportAbort(t, f, output, err, "SECRETBOX_KEYS requires base64-encoded keys")
	require.NotContains(t, string(output), "malformed-fixture-key")
}
