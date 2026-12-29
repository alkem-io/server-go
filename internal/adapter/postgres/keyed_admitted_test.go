package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// A keyed face read given ids whose READ its caller decided in the same read scope (the MCP whiteboard candidates, #55)
// answers as the read that asks it, and leaves that READ out of its demands: READ_META and the rest are still decided.
func TestKeyedFacesTakeTheCallersAdmittedRead(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner := f.actors[0]
	var space, post uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Admitted faces',
 '{"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Board post',p_created_by=>$2),'document') RETURNING id`, space, owner).Scan(&post))
	boards := make([]uuid.UUID, 2)
	for i := range boards {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) SELECT
 create_entity_with_profile('document',$1,NULL,'Board',p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw','content'
 RETURNING id`, post, owner).Scan(&boards[i]))
	}
	store := registeredStore(t, pgscope.New(f.pool))
	read := func(admitted []uuid.UUID) ([]sqlc.ReadKeyedFacesRow, float64) {
		query := app.SubtreeQuery{IDs: boards, Keyed: true, Admitted: admitted, Selection: app.SpaceSelection{
			Fields: []string{"id", "displayName", "about", "description", "url"}, Parents: true}}
		p, _ := store.fullPageParams(&query, nil, nil, len(boards))
		tx := activityViewerTx(t, f.pool, owner, "auto")
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		probe := &cardMessagePlan{Tx: tx}
		rows, err := sqlc.New(probe).ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(p))
		require.NoError(t, err)
		var demands float64
		var visit func(planNode)
		visit = func(n planNode) {
			if n.Function == "authz_evaluate" {
				demands += (n.Rows + n.Discarded) * n.loops()
			}
			for _, child := range n.Children {
				visit(child)
			}
		}
		visit(probe.plan)
		return rows, demands
	}
	asked, askedDemands := read(nil)
	taken, takenDemands := read(boards)
	require.Len(t, taken, len(asked))
	for i := range asked {
		require.Equal(t, asked[i], taken[i])
	}
	answered := map[uuid.UUID]bool{}
	for _, row := range taken {
		if row.ID != nil {
			answered[*row.ID] = true
		}
	}
	for _, board := range boards {
		require.True(t, answered[board], "the keyed read answers %s", board)
	}
	require.Equal(t, askedDemands-float64(len(boards)), takenDemands, "one READ demand fewer per admitted board")
}
