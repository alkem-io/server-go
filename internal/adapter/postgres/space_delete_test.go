package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestSpaceRetirementPlannerReadsCompleteKnowledgeSet(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	owner := createTestUser(t, ctx, pool, "retirement-plan", "retirement-plan@example.test")
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'retirement-source','Retirement source',
 '{"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',$1,$2)`, owner.AccountID, owner.UserID).Scan(&space))
	const contributors = 26
	var created int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(create_agent_graph($1,'retirement-agent-'||i,'Retirement agent '||i,
 'generic','{}','space',$2,p_created_by=>$3)) FROM generate_series(1,$4) AS i`, owner.AccountID, space, owner.UserID, contributors).Scan(&created))
	require.Equal(t, contributors, created)
	actor := app.WithActor(ctx, app.ActorContext{Requester: owner.UserID, Effective: owner.UserID})
	view := beginFixtureView(t, actor, pool)
	q := sqlc.New(view.View)
	preview, err := q.DeletePreflightRows(actor, sqlc.DeletePreflightRowsParams{Node: space, SampleLimit: 25})
	require.NoError(t, err)
	require.Len(t, preview, 25)
	require.EqualValues(t, contributors, *preview[0].Total)
	retirement, err := q.DeletePreflightRows(actor, sqlc.DeletePreflightRowsParams{Node: space, SpaceRetirement: true})
	require.NoError(t, err)
	require.Len(t, retirement, contributors)
	for _, row := range retirement {
		require.NotNil(t, row.Sample)
		require.True(t, *row.Deletable)
	}
	require.NoError(t, view.Commit(actor))
}
