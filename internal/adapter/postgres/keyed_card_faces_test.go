package postgres

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// The cards profile is ReadKeyedFaces with the arms a card read leaves empty compiled out. The card inbox's selection, and
// each of its fields, routes to it and returns ReadKeyedFaces' rows; a field, actor field or capability outside it keeps the
// read on ReadKeyedFaces.
func TestKeyedCardFacesAnswerAsTheKeyedRead(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner := f.actors[0]
	var space, post, document uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Card faces',
 '{"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Card post',p_created_by=>$2),'document') RETURNING id`, space, owner).Scan(&post))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) SELECT
 create_entity_with_profile('document',$1,NULL,'Card document',p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw','content'
 RETURNING id`, post, owner).Scan(&document))
	store := registeredStore(t, pgscope.New(f.pool))
	bound := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	keys := []uuid.UUID{space, owner, post, document}
	// the #419 card inbox's own selection, as its collector builds it for the face read
	card := app.SpaceSelection{Fields: []string{"id", "url", "about", "displayName", "can", "content", "docType", "engine", "contentKind"},
		Can: []string{"read", "edit"}, ActorFields: []string{"id"}, Parents: true, ReferencePaths: []string{"about.displayName", "can.read"},
		CommentRoom: &app.SpaceSelection{Fields: []string{"id"}}, PostFields: app.PostReadFields{Content: true,
			Selected: []string{"url", "about", "can", "content"}, DocumentFields: []string{"id", "docType", "engine", "can"}, PollVotes: true,
			ContributorRefsOnly: true, PostCan: []string{"read"}, DocumentCan: []string{"read", "edit"}}}
	with := func(fields, actorFields, can []string) app.SpaceSelection {
		selection := card
		selection.Fields, selection.ActorFields, selection.Can = fields, actorFields, can
		return selection
	}
	params := func(selection app.SpaceSelection) sqlc.ReadSubtreePageParams {
		query := app.SubtreeQuery{IDs: keys, Keyed: true, Selection: selection}
		p, _ := store.fullPageParams(&query, nil, nil, len(keys))
		return p
	}
	var routed []string
	sameRows := func(t *testing.T, selection app.SpaceSelection) {
		t.Helper()
		p := params(selection)
		require.True(t, cardFaces(p), "the selection is inside the card envelope")
		routed = append(routed, p.Fields...)
		var cards []sqlc.ReadCardFacesRow
		var keyed []sqlc.ReadKeyedFacesRow
		require.NoError(t, store.WithReadTransaction(bound, func(ctx context.Context, b *BoundStore) error {
			var err error
			if cards, err = b.q.ReadCardFaces(ctx, sqlc.ReadCardFacesParams(p)); err != nil {
				return err
			}
			keyed, err = b.q.ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(p))
			return err
		}))
		answered := map[uuid.UUID]bool{}
		require.Len(t, cards, len(keyed))
		for i := range keyed {
			require.Equal(t, sqlc.ReadSubtreePageRow(keyed[i]), sqlc.ReadSubtreePageRow(cards[i]))
			if keyed[i].ID != nil {
				answered[*keyed[i].ID] = true
			}
		}
		for _, key := range keys {
			require.True(t, answered[key], "the keyed read answers %s", key)
		}
	}
	for _, field := range card.Fields {
		t.Run(field, func(t *testing.T) { sameRows(t, with([]string{"id", field}, card.ActorFields, card.Can)) })
	}
	t.Run("the card selection", func(t *testing.T) { sameRows(t, card) })
	slices.Sort(routed)
	require.Equal(t, cardFields, slices.Compact(routed), "the loop covers every field of the envelope, and the envelope no other")
	for _, outside := range []app.SpaceSelection{with([]string{"id", "tags"}, nil, nil), with([]string{"id", "tagline"}, nil, nil),
		with([]string{"id"}, []string{"id", "displayName"}, nil), with([]string{"id"}, nil, []string{"read", "update"})} {
		require.False(t, cardFaces(params(outside)), "%v %v %v is outside the card envelope", outside.Fields, outside.ActorFields, outside.Can)
	}
	page, err := store.ReadSubtreePage(bound, app.SubtreeQuery{IDs: keys, Keyed: true, Selection: app.SpaceSelection{Fields: []string{"id", "tags"}}},
		nil, nil, len(keys))
	require.NoError(t, err)
	require.NotNil(t, page.Headers[space])
}
