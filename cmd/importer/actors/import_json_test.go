package actors_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestImportJSONQueryFailures(t *testing.T) {
	for _, test := range []struct {
		name, sourceSQL, writeSQL, relation string
		args                                []any
	}{
		{"source", "SELECT payload FROM missing_source", "INSERT INTO import_json_writes SELECT jsonb_array_length($1::jsonb)", "missing_source", nil},
		{"write", "SELECT $1::jsonb", "INSERT INTO missing_target SELECT $1::jsonb", "missing_target", []any{"[]"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testkit.EmptyDatabase(t)
			_, err := db.Exec(t.Context(), "CREATE TABLE import_json_writes (n integer)")
			require.NoError(t, err)
			source, err := db.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = source.Rollback(t.Context()) }()
			target, err := db.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = target.Rollback(t.Context()) }()
			report := actors.Report{}
			err = actors.ImportJSON(t.Context(), source, target, report, test.sourceSQL, test.writeSQL, "import_json_report", test.args...)
			require.ErrorContains(t, err, test.relation)
			require.Empty(t, report)
			if test.name == "source" {
				var writes int
				require.NoError(t, target.QueryRow(t.Context(), "SELECT count(*) FROM import_json_writes").Scan(&writes))
				require.Zero(t, writes)
			}
		})
	}
}
