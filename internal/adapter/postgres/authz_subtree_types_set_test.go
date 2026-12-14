package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// authz_subtree_batch takes p_types as a set, as the walker it replaces (x = ANY(p_types)): a repeated type neither
// re-scans nor re-emits a child, so a page of two over a parent with two children is the same page with the type
// listed once or twice.
func TestSubtreeBatchTypesAreASet(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	second := uuid.Must(uuid.NewV7())
	setup, err := w.pool.Begin(ctx)
	require.NoError(t, err)
	_, err = setup.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = setup.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES ($1,'organization',platform_id(),$2)`, second, w.owner)
	require.NoError(t, err)
	require.NoError(t, setup.Commit(ctx))
	page := func(types string) []string {
		tx := w.bound(t, ctx, w.pool)
		defer func() { _ = tx.Rollback(context.Background()) }()
		rows, err := tx.Query(ctx, `SELECT rank::text||'|'||id::text||'|'||coalesce(parent_id::text,'')||'|'||coalesce(privileges::text,'')
 ||'|'||coalesce(cursor_valid::text,'')||'|'||coalesce(ended::text,'')
 FROM public.authz_subtree_batch(platform_id(),false,1,false,`+types+`::public.authz_entity_type[],'{READ,READ_META}',NULL,false,2)
 b(rank,id,depth,parent_id,privileges,cursor_valid,visited,resume_after,ended) ORDER BY rank`)
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var r string
			require.NoError(t, rows.Scan(&r))
			out = append(out, r)
		}
		require.NoError(t, rows.Err())
		return out
	}
	once, twice := page(`'{organization}'`), page(`'{organization,organization}'`)
	require.Len(t, once, 3, "the status row and a page of two organizations")
	require.Equal(t, once, twice)
}
