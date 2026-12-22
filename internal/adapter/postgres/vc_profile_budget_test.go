package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The database must withhold the entire page's text before the driver receives
// an over-budget snapshot. Test a byte boundary across two multibyte profiles.
func TestVCKnowledgeProfileBudgetBeforeTransfer(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	owner, account := modelUser(t, pool)
	ids := make([]uuid.UUID, 2)
	const title, description = "Café team", "今週の予定"
	for i := range ids {
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,$2,
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>$3,p_created_by=>$4)`, "budget-"+uuid.NewString(), title, account, owner).Scan(&ids[i]))
	}
	_, err := pool.Exec(ctx, `UPDATE profile SET description=$2,updated_at=now() WHERE entity_id=ANY($1)`, ids, description)
	require.NoError(t, err)
	viewer := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	size := int64(len(ids) * (len(title) + len(description)))
	for _, tc := range []struct {
		name     string
		limit    int64
		overflow bool
	}{{"ordinary", 0, false}, {"exact", size, false}, {"over by one byte", size - 1, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []sqlc.ReadSubtreePageRow
			require.NoError(t, pgscope.New(pool).Read(viewer, time.Minute, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
				var err error
				rows, err = sqlc.New(view).ReadSubtreePage(ctx, sqlc.ReadSubtreePageParams{
					Ids: ids, Root: &uuid.Nil, First: int64(len(ids)), Fields: []string{"about", "displayName", "description"}, ProfileByteLimit: tc.limit,
				})
				return err
			}))
			seen := make([]uuid.UUID, 0, len(ids))
			for _, row := range rows {
				if row.ID == nil {
					continue
				}
				seen = append(seen, *row.ID)
				require.Equal(t, tc.overflow, row.ProfileOverflow)
				if tc.overflow {
					require.Nil(t, row.DisplayName)
					require.Nil(t, row.ProfileDescription)
				} else {
					require.Equal(t, new(title), row.DisplayName)
					require.Equal(t, new(description), row.ProfileDescription)
				}
			}
			require.ElementsMatch(t, ids, seen)
		})
	}
}
