package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The invite picker's directory sorts the candidates on the reads its order needs and checks activity and the entry role
// only for the rows its page takes; each page row's open requests are read by its key, not every page row's again
// (server-go#216).
func TestInviteDirectoryChecksOnlyThePagesCandidates(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	var admin, org uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'directory-admin@fixture.invalid','Directory','Admin','Directory admin')->>'user_id')::uuid`).Scan(&admin))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('directory-org','Directory org',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, admin).Scan(&org))
	_, err := pool.Exec(ctx, `SELECT count(create_membership_request(uuidv7(),$1,'membership_invitation',
 (create_user_graph(NULL,'aaa-directory-'||n||'@fixture.invalid','Aaa','Candidate','Aaa candidate '||lpad(n::text,2,'0'))->>'user_id')::uuid,
 NULL,ARRAY['associate']::authz_credential_role[],'m',NULL,NULL,$2,now(),NULL,false)) FROM generate_series(1,40) n`, org, admin)
	require.NoError(t, err)

	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL track_functions='all'`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `SET LOCAL enable_seqscan=off`) // a 40-row table may be scanned by cost; the keyed read is the claim
		require.NoError(t, err)
		const work = `SELECT (SELECT COALESCE(sum(calls),0) FROM pg_stat_xact_user_functions WHERE funcname='actor_active')::bigint,
 (SELECT COALESCE(sum(seq_tup_read+COALESCE(idx_tup_fetch,0)),0) FROM pg_stat_xact_user_tables WHERE relname='membership_request')::bigint`
		var calls, scans, actors int64
		require.NoError(t, tx.QueryRow(ctx, work).Scan(&calls, &scans))
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM entity WHERE entity_type='user'`).Scan(&actors))
		rows, err := sqlc.New(tx).MembershipInviteDirectory(ctx, sqlc.MembershipInviteDirectoryParams{EntryRole: "associate", Resource: org,
			Role: "associate", ActorKinds: []string{"user"}, PageSize: 5})
		require.NoError(t, err)
		require.Len(t, rows, 5)
		for i, row := range rows {
			require.Equal(t, "Aaa candidate "+string(rune('0'+(i+1)/10))+string(rune('0'+(i+1)%10)), row.DisplayName)
			require.True(t, row.Invited)
		}
		var afterCalls, afterScans int64
		require.NoError(t, tx.QueryRow(ctx, work).Scan(&afterCalls, &afterScans))
		require.Greater(t, actors, int64(40))
		require.LessOrEqual(t, afterCalls-calls, int64(5), "the activity check runs for the page's rows, not for all %d users", actors)
		require.LessOrEqual(t, afterScans-scans, int64(5), "one open request per page row, read once")
		return nil
	}))
}
