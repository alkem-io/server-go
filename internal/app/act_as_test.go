package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

// A bound pair evaluates as the effective actor and stamps the attributed one (BRIEF-act-as-v5 M3): structural agency
// and an unrevealing grant stamp the effective actor, a revealing grant the requester; an unbound or anonymous request
// stamps its verdict actor, and so does a context rebound to another pair; a pair for another requester, an anonymous or
// unbound request is refused, so the caller refuses before its transaction.
func TestActAsBindsThePairAndAttributesByTheRevealChoice(t *testing.T) {
	r, e := uuid.New(), uuid.New()
	base := WithActor(context.Background(), ActorContext{Requester: r, Effective: r, KratosID: uuid.New()})
	for _, c := range []struct {
		identity ActingIdentity
		stamped  uuid.UUID
	}{
		{ActingIdentity{Requester: r, Effective: e}, e},
		{ActingIdentity{Requester: r, Effective: e, ViaGrant: true}, e},
		{ActingIdentity{Requester: r, Effective: e, ViaGrant: true, RevealPerformer: true}, r},
		{ActingIdentity{Requester: r, Effective: e, RevealPerformer: true}, e},
	} {
		ctx, err := ActAs(base, c.identity)
		require.NoError(t, err)
		actor := ActorFrom(ctx)
		require.Equal(t, [2]uuid.UUID{r, e}, [2]uuid.UUID{actor.Requester, actor.Effective})
		require.Equal(t, ActorFrom(base).KratosID, actor.KratosID)
		require.Equal(t, e, VerdictActor(ctx))
		require.Equal(t, c.stamped, AttributedActor(ctx))
	}
	require.Equal(t, r, AttributedActor(base))
	anonymous := WithActor(context.Background(), ActorContext{Anonymous: true})
	for _, refused := range []struct {
		requester ActorContext // the request's binding; zero = unbound
		identity  ActingIdentity
	}{
		{ActorFrom(base), ActingIdentity{Requester: uuid.New(), Effective: e}}, // admitted for another requester
		{ActorFrom(base), ActingIdentity{Requester: r}},                        // no effective actor
		{ActorFrom(anonymous), ActingIdentity{Requester: entity.AnonymousActorID, Effective: e}},
		{ActorContext{}, ActingIdentity{Requester: r, Effective: e}}, // unbound request
	} {
		bound, err := ActAs(WithActor(context.Background(), refused.requester), refused.identity)
		require.ErrorIs(t, err, ErrActorUnbound, "the caller must refuse before its transaction")
		require.Nil(t, bound)
	}
	revealing, err := ActAs(base, ActingIdentity{Requester: r, Effective: e, ViaGrant: true, RevealPerformer: true})
	require.NoError(t, err)
	require.Equal(t, r, AttributedActor(revealing))
	require.Equal(t, e, AttributedActor(WithActor(revealing, ActorContext{Requester: e, Effective: e})), "a rebinding drops the pair's attribution")
	require.Equal(t, entity.AnonymousActorID, AttributedActor(WithActor(revealing, ActorContext{Anonymous: true})))
}
