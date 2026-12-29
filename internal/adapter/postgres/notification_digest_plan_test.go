package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNotificationDigestRoomsReadsRecipientKeys(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "SET enable_seqscan = off")
	require.NoError(t, err)
	plan, err := explainGeneric(ctx, conn.Conn(), sqlc.NotificationDigestRooms)
	require.NoError(t, err)

	for _, want := range []struct {
		relation, alias, keys string
	}{
		{"credential", "c", `actor_id = \$\d+`},
		{"credential", "c_1", `resource_id = ANY`}, // each readable room's joined members
		{"room", "candidate", `id = ANY`},
		{"profile", "p", `entity_id = ANY`},
		{"notification_preference", "preference", `user_id = \$\d+.*purpose_id = purpose.id`},
	} {
		scans := plan.matchingScans(scanIdentity{"public", want.relation, want.alias})
		require.Len(t, scans, 1, want.relation)
		require.Regexp(t, want.keys, scans[0].IndexCond+scans[0].RecheckCond, want.relation)
	}
}
