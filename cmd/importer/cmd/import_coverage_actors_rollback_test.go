package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func requireActorImportAbort(t *testing.T, f *importFixture, output []byte, err error, message string) {
	t.Helper()
	require.ErrorContains(t, err, message)
	require.NotContains(t, string(output), "import complete")
	_, err = os.Stat(f.output)
	require.ErrorIs(t, err, os.ErrNotExist)
	var initialized, mapping bool
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT to_regclass('import_mapping.entity_ids') IS NOT NULL`).Scan(&mapping))
	require.False(t, mapping)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT to_regclass('public.entity') IS NOT NULL`).Scan(&initialized))
	if initialized {
		var rows int
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity
 WHERE id=$1 OR entity_type='ai_persona' OR id IN
 (SELECT entity_id FROM entity_marker WHERE name LIKE 'legacy-unrecorded-%')`, f.users[0].ID).Scan(&rows))
		require.Zero(t, rows, "offline import rows must roll back with the load")
	}
}

func TestImporterCoverageActorsRejectsUnreadableSynapseCapture(t *testing.T) {
	f := newImportFixture(t, "Coverage actor")
	f.bindDSNs(t)
	path := filepath.Join(f.dir, "missing-synapse.dsn")
	output, err := f.run(t, "--synapse-dsn-file", path)
	requireActorImportAbort(t, f, output, err, "open Synapse capture")
	require.ErrorIs(t, err, os.ErrNotExist)
}
