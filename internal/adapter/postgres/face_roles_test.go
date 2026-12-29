package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// An id a page reaches both as an actor and as a parent answers both faces, never one picked by the plan (#452). A face
// batch keys a pack and asks its host as an actor, so the organization hosting the pack is an actor reference and, as the
// pack's ancestor, a parent reference. Its node face serves the display name only the parent selection asks, and its actor
// face, carried on the node face, answers the actor selection, which does not ask it.
func TestAnIDReachedAsActorAndParentAnswersBothFaces(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner := f.actors[0]
	store := registeredStore(t, pgscope.New(f.pool))
	var organization, pack uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Faced organization',p_created_by=>$1)->>'organization_id')::uuid`,
		owner).Scan(&organization))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_pack',a.id,'faced-pack','Faced pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}') FROM entity a WHERE a.parent_id=$1 AND a.entity_type='account'`,
		organization, owner).Scan(&pack))
	bound := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	page, err := store.ReadSubtreePage(bound, app.SubtreeQuery{IDs: []uuid.UUID{pack}, Actors: []uuid.UUID{organization}, Keyed: true, Selection: app.SpaceSelection{
		Fields: []string{"id", "host", "displayName"}, ActorFields: []string{"id"}, Parents: true}}, nil, nil, 1)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{pack}, page.Rows, "the page lists its key once")
	node := page.Headers[organization]
	require.NotNil(t, node, "the organization is faced")
	require.False(t, node.Details.IsActor, "its node face keeps its slot")
	require.True(t, node.Details.ReadFieldVerdicts["displayName"], "the parent selection's field is allowed")
	require.NotNil(t, node.DisplayName)
	require.Equal(t, "Faced organization", *node.DisplayName, "and served")
	actor := page.Headers.Actor(organization)
	require.NotNil(t, actor, "its actor face answers too")
	require.True(t, actor.Details.IsActor)
	require.Contains(t, actor.Details.ReadFieldVerdicts, "id")
	require.NotContains(t, actor.Details.ReadFieldVerdicts, "displayName", "the actor selection does not ask it")
}
