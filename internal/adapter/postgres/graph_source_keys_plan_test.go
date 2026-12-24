package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/testkit"
)

// GraphSourceKeys reads the template's subtree by parent and its detail rows by key, never a whole table (#117).
func TestGraphSourceKeysReadsTheSourceSubtreeByKey(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "SET enable_seqscan = off")
	require.NoError(t, err)
	plan, err := explainGeneric(ctx, conn.Conn(), sqlc.GraphSourceKeys)
	require.NoError(t, err)

	for _, want := range []struct {
		relation, alias, keys string
	}{
		{"entity", "e", `^\(e\.id = \$1\)$`},
		{"entity", "e_1", `^\(\(e_1\.entity_type = ANY .*\) AND \(e_1\.parent_id = w_1\.id\)\)$`},
		{"post", "p", `^\(p\.id = c\.id\)$`},
		{"space", "s", `^\(s\.id = x\.id\)$`},
		{"post", "p_1", `^\(p_1\.id = x\.id\)$`},
		{"document", "d", `^\(d\.id = x\.id\)$`},
	} {
		scans := plan.matchingScans(scanIdentity{"public", want.relation, want.alias})
		require.Len(t, scans, 1, want.alias)
		require.Regexp(t, want.keys, scans[0].IndexCond, want.alias)
	}
}
