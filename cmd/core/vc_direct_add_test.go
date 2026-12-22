package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// An admin can pick and add the root space account's contributor. An invitation
// is still required for a contributor owned by another account.
func TestContributorRootSpaceDirectAdd(t *testing.T) {
	f, account := contributorWriteFixture(t, 1)
	var result struct {
		CreateAgent struct{ Node struct{ ID uuid.UUID } }
	}
	vars := contributorInput(account, "Direct add contributor", map[string]any{"engine": "generic", "knowledge_source": "none"})
	require.Empty(t, f.call(t, f.admin, createContributorDocument, vars, &result))
	own := result.CreateAgent.Node.ID
	require.NotEqual(t, uuid.Nil, own)
	var other uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_agent_graph(
    (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Different account',
    'generic','{}','none',NULL,p_created_by=>$1)->>'agent_id')::uuid`, f.outsider).Scan(&other))
	require.NotEqual(t, uuid.Nil, other)

	const list = `query($space:UUID!){
    candidates(resource:$space,role:"member",entry:DIRECT,actorType:"virtual_contributor",first:10){
      edges{node{id}}
    }
 }`
	const assign = `mutation($space:UUID!, $actor:UUID!, $roles:[String!]!) {
    setRoles(resource:$space, actor:$actor, roles:$roles) { node { id } }
 }`
	space := map[string]any{"space": f.space}
	pick := func() []uuid.UUID {
		t.Helper()
		var response struct {
			Candidates struct {
				Edges []struct{ Node struct{ ID uuid.UUID } }
			}
		}
		require.Empty(t, f.call(t, f.admin, list, space, &response))
		ids := make([]uuid.UUID, 0, len(response.Candidates.Edges))
		for _, edge := range response.Candidates.Edges {
			ids = append(ids, edge.Node.ID)
		}
		return ids
	}
	add := func(actor, agent uuid.UUID) []string {
		t.Helper()
		return f.call(t, actor, assign, map[string]any{"space": f.space, "actor": agent, "roles": []string{"member"}}, new(any))
	}
	check := func(agent uuid.UUID, want int) {
		t.Helper()
		var members int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential
    WHERE resource_id=$1 AND actor_id=$2 AND role::text='member'`, f.space, agent).Scan(&members))
		require.Equal(t, want, members)
	}
	require.NotEmpty(t, f.call(t, f.outsider, list, space, new(any)))
	require.NotEmpty(t, add(f.outsider, own))
	check(own, 0)
	require.Equal(t, []uuid.UUID{own}, pick())
	require.NotEmpty(t, add(f.admin, other))
	check(other, 0)
	require.Empty(t, add(f.admin, own))
	check(own, 1)
	require.Empty(t, pick())
}

// A space administrator who can add an account contributor does not have
// the general direct-assignment privilege. The user picker must report a refusal.
func TestContributorPickerKeepsNonContributorRefusal(t *testing.T) {
	f, _ := contributorWriteFixture(t, 1)
	const list = `query($space:UUID!, $kind:String!) {
   candidates(resource:$space,role:"member",entry:DIRECT,actorType:$kind,first:10){
     edges{node{id}}
   }
 }`
	for _, kind := range []string{"user", "organization"} {
		t.Run(kind, func(t *testing.T) {
			require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, list, map[string]any{"space": f.space, "kind": kind}, new(any)))
		})
	}
}

// Open member offers recheck the untyped role on every redemption, including
// after a move from a subspace to the platform.
func TestContributorKeepsGeneralMembershipOffer(t *testing.T) {
	f, _ := contributorWriteFixture(t, 1)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	var admission app.OfferAdmission
	err := f.store.WithOffer(ctx, func(ctx context.Context, tx app.OfferTransaction) error {
		var err error
		admission, err = tx.OfferAdmission(ctx, f.space, "member")
		return err
	})
	require.NoError(t, err)
	require.Equal(t, "ASSIGN", string(admission.Privilege))
	require.False(t, admission.GuestOnly)
}

func TestContributorEmptyDirectPickerUsesItsDeclaration(t *testing.T) {
	f, _ := contributorWriteFixture(t, 1)
	const list = `query($space:UUID!, $kind:String) {
   candidates(resource:$space,role:"member",entry:DIRECT,actorType:$kind,first:10){
     edges{node{id}}
   }
 }`
	var response struct {
		Candidates struct{ Edges []any }
	}
	require.Empty(t, f.call(t, f.admin, list, map[string]any{"space": f.space, "kind": "virtual_contributor"}, &response))
	require.Empty(t, response.Candidates.Edges)
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, list, map[string]any{"space": f.space}, new(any)))
}
