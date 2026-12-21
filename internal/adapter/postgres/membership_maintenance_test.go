package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A page's can.join reads each distinct parent's ancestors once: one child and six children of one parent read the same.
func TestMembershipMaintenanceReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	user := func() (id, account uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Maintenance','User','Maintenance user') g) x`, uuid.NewString()+"@example.test").Scan(&id, &account))
		return id, account
	}
	creator, account := user()
	space := func(parent *uuid.UUID) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(COALESCE($1,platform_id()),$2,'Space',
 '{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":true,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 CASE WHEN $1::uuid IS NULL THEN $3::uuid END,$4)`, parent, "maintenance-"+uuid.NewString(), account, creator).Scan(&id))
		return id
	}
	top := space(nil)
	children := make([]uuid.UUID, 6)
	for i := range children {
		children[i] = space(&top)
	}
	joiner, _ := user()
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	depth := 1
	scans := func(n int) (delta int64) {
		actor := app.WithActor(ctx, app.ActorContext{Requester: joiner, Effective: joiner})
		require.NoError(t, pgscope.New(pool).Read(actor, time.Minute, pgx.TxOptions{}, func(ctx context.Context, view *pgscope.View) error {
			headers := app.BootDocument{}
			for _, id := range children[:n] {
				headers[id] = &app.NodeHeader{ID: id, Type: "space", ParentID: &top,
					Details: app.NodeDetails{Depth: &depth, ReadFieldVerdicts: map[string]bool{"can.join": true}}}
			}
			const count = `SELECT COALESCE(sum(idx_scan),0)::bigint FROM pg_stat_xact_user_tables WHERE relname='entity'`
			var before int64
			if err := view.QueryRow(ctx, count).Scan(&before); err != nil {
				return err
			}
			if err := readSpaceJoin(ctx, store.BindView(view), headers); err != nil {
				return err
			}
			if err := view.QueryRow(ctx, count).Scan(&delta); err != nil {
				return err
			}
			delta -= before
			return nil
		}))
		return delta
	}
	one := scans(1)
	require.Positive(t, one)
	require.Equal(t, one, scans(len(children)), "entity index scans")
}

// The navigation read answers only can.read; a selection that asks for can.join takes the full page, whose readSpaceJoin
// applies the ancestor check, and the join preview trusts a can.join that page read.
func TestSpaceNavigationNeverServesCanJoin(t *testing.T) {
	t.Parallel()
	query := app.SubtreeQuery{Root: entity.PlatformID, MaxDepth: 2, Types: []string{"space"}, StopAt: []string{"template"},
		Selection: app.SpaceSelection{Fields: []string{"id", "can"}, Can: []string{"read"}}}
	require.True(t, spaceNavigationOnly(query))
	query.Selection.Can = []string{"read", "join"}
	require.False(t, spaceNavigationOnly(query))
}
