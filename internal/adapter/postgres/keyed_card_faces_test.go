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

// The cards profile is ReadKeyedFaces with the arms a card read leaves empty compiled out, so both statements return the
// same rows for a card read; a field that opens such an arm keeps the read on ReadKeyedFaces.
func TestKeyedCardFacesAnswerAsTheKeyedRead(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner := f.actors[0]
	var space uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Card faces',
 '{"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	store := registeredStore(t, pgscope.New(f.pool))
	card := app.SubtreeQuery{IDs: []uuid.UUID{space, owner}, Keyed: true,
		Selection: app.SpaceSelection{Fields: []string{"id", "displayName", "url"}, Can: []string{"read"}}}
	params, _ := store.fullPageParams(&card, nil, nil, 2)
	require.True(t, cardFaces(params))
	tagged := app.SubtreeQuery{IDs: card.IDs, Keyed: true, Selection: app.SpaceSelection{Fields: []string{"id", "tags"}}}
	taggedParams, _ := store.fullPageParams(&tagged, nil, nil, 2)
	require.False(t, cardFaces(taggedParams), "tags open the tag arms the cards profile compiles out")

	var cards []sqlc.ReadCardFacesRow
	var keyed []sqlc.ReadKeyedFacesRow
	bound := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	require.NoError(t, store.WithReadTransaction(bound, func(ctx context.Context, b *BoundStore) error {
		var err error
		if cards, err = b.q.ReadCardFaces(ctx, sqlc.ReadCardFacesParams(params)); err != nil {
			return err
		}
		keyed, err = b.q.ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(params))
		return err
	}))
	require.NotEmpty(t, keyed)
	require.Len(t, cards, len(keyed))
	for i := range keyed {
		require.Equal(t, sqlc.ReadSubtreePageRow(keyed[i]), sqlc.ReadSubtreePageRow(cards[i]))
	}
	page, err := store.ReadSubtreePage(bound, tagged, nil, nil, 2)
	require.NoError(t, err)
	require.NotNil(t, page.Headers[space])
}
