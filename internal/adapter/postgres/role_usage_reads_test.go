package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// A role limit counts a resource's pending invitations from its requests alone: the resource's other children (posts,
// callouts, documents) are not read, so a limit on a large space costs what its requests cost (#432's Pi run, a Lead link
// on the largest space).
func TestRoleUsageReadsOnlyTheResourcesRequests(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	owner := createTestUser(t, ctx, pool, "usage-owner", "usage-owner@example.test")
	invitee := createTestUser(t, ctx, pool, "usage-invitee", "usage-invitee@example.test")
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'usage-reads','Usage reads',$1,$2,$3)`,
		activityFacts, owner.AccountID, owner.UserID).Scan(&space))
	_, err := pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Board '||g,NULL,NULL,$2,'excalidraw'),'excalidraw','standalone'
 FROM generate_series(1,60) g`, space, owner.UserID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `SELECT create_membership_request(uuidv7(),$1,'membership_invitation',$2,NULL,ARRAY['member']::authz_credential_role[],
 'm',NULL,NULL,$3,now(),NULL,false)`, space, invitee.UserID, owner.UserID)
	require.NoError(t, err)
	// 200 pending invitations to another space, so the platform's open invitations are no cheaper a way to the count than
	// the space's children; statistics as on a served database.
	var other uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'usage-other','Usage other',$1,$2,$3)`,
		activityFacts, owner.AccountID, owner.UserID).Scan(&other))
	_, err = pool.Exec(ctx, `SELECT count(create_membership_request(uuidv7(),$1,'membership_invitation',
 (create_user_graph(NULL,'usage-other-'||n||'@example.test','Usage','Other','Usage other '||n)->>'user_id')::uuid,
 NULL,ARRAY['member']::authz_credential_role[],'m',NULL,NULL,$2,now(),NULL,false)) FROM generate_series(1,200) n`, other, owner.UserID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE entity, membership_request`)
	require.NoError(t, err)

	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL enable_seqscan=off`)
		require.NoError(t, err)
		const probes = `SELECT COALESCE(sum(idx_scan+idx_tup_fetch) FILTER (WHERE relname='membership_request'),0)::bigint,
 COALESCE(sum(idx_tup_fetch) FILTER (WHERE relname='entity'),0)::bigint FROM pg_stat_xact_user_tables`
		var requestsBefore, requestsAfter, entitiesBefore, entitiesAfter, usage int64
		require.NoError(t, tx.QueryRow(ctx, probes).Scan(&requestsBefore, &entitiesBefore))
		require.NoError(t, tx.QueryRow(ctx, `SELECT membership_role_usage($1,'member','user','actor_type',true)`, space).Scan(&usage))
		require.NoError(t, tx.QueryRow(ctx, probes).Scan(&requestsAfter, &entitiesAfter))
		require.Equal(t, int64(2), usage, "the owner's membership and the pending invitation")
		require.LessOrEqual(t, requestsAfter-requestsBefore, int64(10), "the space's one request is read (6 index reads), not the 200 other invitations (206)")
		require.LessOrEqual(t, entitiesAfter-entitiesBefore, int64(10), "the request's entity row is read by its type and parent (5 fetches), not the space's 61 children (65)")
		return nil
	}))
}
