package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterCoverageSpacesRecordsClassifiedRefusal(t *testing.T) {
	f := newImportFixture(t, "Receipt host")
	root, refused := f.spaces[0], f.spaces[8]
	f.exec(t, `UPDATE actor SET "nameID"='Legacy Space Handle' WHERE id=$1;
 UPDATE space SET "aboutId"=NULL WHERE id=$2`, root, refused)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, "%s", out)
	var handle string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, f.importedSpaceID(t, root)).Scan(&handle))
	require.Equal(t, "legacy-space-handle", handle)
	var mapped bool
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM import_mapping.entity_ids WHERE source_table='space' AND source_id=$1)`, refused).Scan(&mapped))
	require.False(t, mapped)
	data, err := os.ReadFile(f.output) // #nosec G304 -- private synthetic fixture receipt.
	require.NoError(t, err)
	var result struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(data, &result))
	require.Contains(t, result.Counts["handle/served_url"].AlteredIDs, root)
	refusal := result.Counts["source_census/space"].Refusals["space-about-missing"]
	require.EqualValues(t, 1, refusal.Count)
	require.Equal(t, []uuid.UUID{refused}, refusal.IDs)
}
