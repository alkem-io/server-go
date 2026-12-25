package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// Deleting an offer, as the clean-up does, finds the requests whose decided_by names it by key: with sequential scans
// disabled, as the plan guard's generic-key rule asks, the requests other actors decided are not read (server-go#329).
func TestDeletingAnOfferReadsNoUnrelatedRequests(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	var decider, org uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'offer-decider@fixture.invalid','Offer','Decider','Offer decider')->>'user_id')::uuid`).Scan(&decider))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('offer-cleanup-org','Offer clean-up org',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, decider).Scan(&org))
	offers := `WITH spine AS (
 SELECT create_entity_with_profile('membership_request',$1::uuid,NULL,NULL,p_created_by=>$2::uuid) AS id FROM generate_series(1,$3::int)
), request AS (
 INSERT INTO membership_request(id,kind,state,machine,roles,token_hash,decided_by)
 SELECT id,'membership_offer','open','membership_request:offer',ARRAY['associate']::authz_credential_role[],sha256(id::text::bytea),$4::uuid
 FROM spine RETURNING id
)
INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT id,'membership_request','lifecycle_state','membership_request:offer',ROW('string',NULL,NULL,'open')::authz_scalar FROM request
RETURNING entity_id`
	_, err := pool.Exec(ctx, offers, org, decider, 300, decider)
	require.NoError(t, err)
	var offer uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, offers, org, decider, 1, nil).Scan(&offer))

	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		const read = `SELECT COALESCE(sum(seq_tup_read+COALESCE(idx_tup_fetch,0)),0)::bigint FROM pg_stat_xact_user_tables WHERE relname='membership_request'`
		var before, after int64
		_, err := tx.Exec(ctx, `SET LOCAL enable_seqscan=off`)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, read).Scan(&before))
		_, err = tx.Exec(ctx, `DELETE FROM entity WHERE id=$1`, offer)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(ctx, read).Scan(&after))
		require.LessOrEqual(t, after-before, int64(2), "the offer's own row, not the 300 requests the decider decided")
		return nil
	}))
}
