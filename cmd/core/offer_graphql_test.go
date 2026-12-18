package main

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestOfferGraphQLListingAndDenials(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	board := f.whiteboard
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT parent_id,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar FROM entity WHERE id=$1
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, board)
	require.NoError(t, err)
	grantTestOfferIssuer(t, f)

	const create = `mutation($id:UUID!,$role:String!,$expiry:DateTime,$limit:Int) {
  createOffer(target:$id,role:$role,expiresAt:$expiry,useLimit:$limit) { id offerToken }
}`
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	for _, refusal := range []struct {
		name string
		vars map[string]any
		code string
	}{
		{"zero limit", map[string]any{"id": board, "role": "guest-contributor", "limit": 0}, "VALIDATION"},
		{"oversized limit", map[string]any{"id": board, "role": "guest-contributor", "limit": 1 << 31}, "VALIDATION"},
		{"past deadline", map[string]any{"id": board, "role": "guest-contributor", "expiry": expires.Add(-2 * time.Hour)}, "VALIDATION"},
		{"empty role", map[string]any{"id": board, "role": ""}, "VALIDATION"},
		{"zero target", map[string]any{"id": uuid.Nil, "role": "guest-contributor"}, "VALIDATION"},
		{"noninvitable role", map[string]any{"id": board, "role": "owner"}, "NOT_FOUND"},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			require.Equal(t, []string{refusal.code}, f.call(t, f.admin, create, refusal.vars, nil))
		})
	}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, entity.AnonymousActorID, create,
		map[string]any{"id": board, "role": "guest-contributor"}, nil))

	const list = `query($id:UUID!) { node(id:$id) { id ... on Document {
  offers { id offerToken state expiresAt roles resource { id } createdBy { id } }
} } }`
	type offerView struct {
		ID         uuid.UUID
		OfferToken *string
		State      string
		ExpiresAt  time.Time
		Roles      []string
		Resource   struct{ ID uuid.UUID }
		CreatedBy  *struct{ ID uuid.UUID }
	}
	type documentOffers struct {
		ID     uuid.UUID
		Offers []offerView
	}
	read := func(t *testing.T, actor uuid.UUID) []offerView {
		t.Helper()
		var result struct{ Node documentOffers }
		require.Empty(t, f.call(t, actor, list, map[string]any{"id": board}, &result))
		require.Equal(t, board, result.Node.ID, "the document itself is readable")
		require.NotNil(t, result.Node.Offers)
		return result.Node.Offers
	}
	t.Run("refused creates leave no offer", func(t *testing.T) {
		require.Empty(t, read(t, f.admin))
	})

	type issuedOffer struct {
		CreateOffer struct {
			ID         uuid.UUID
			OfferToken string
		}
	}
	var issued issuedOffer
	require.Empty(t, f.call(t, f.admin, create, map[string]any{
		"id": board, "role": "guest-contributor", "expiry": expires, "limit": 1,
	}, &issued))
	require.NotEqual(t, uuid.Nil, issued.CreateOffer.ID)
	require.NotEmpty(t, issued.CreateOffer.OfferToken)
	t.Run("issuer can list an offer without its token", func(t *testing.T) {
		listed := read(t, f.admin)
		require.Len(t, listed, 1)
		offer := listed[0]
		require.Equal(t, issued.CreateOffer.ID, offer.ID)
		require.Nil(t, offer.OfferToken)
		require.Equal(t, "OPEN", offer.State)
		require.WithinDuration(t, expires, offer.ExpiresAt, 0)
		require.Equal(t, []string{"guest-contributor"}, offer.Roles)
		require.Equal(t, board, offer.Resource.ID)
		require.NotNil(t, offer.CreatedBy)
		require.Equal(t, f.admin, offer.CreatedBy.ID)
	})
	t.Run("document reader cannot list offers", func(t *testing.T) {
		require.Empty(t, read(t, f.member))
	})

	t.Run("document reader cannot revoke an offer", func(t *testing.T) {
		const revoke = `mutation($id:UUID!) { revokeOffer(id:$id) { request { id state } } }`
		id := issued.CreateOffer.ID
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, revoke, map[string]any{"id": id}, nil))
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, entity.AnonymousActorID, revoke, map[string]any{"id": id}, nil))
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, id).Scan(&state))
		require.Equal(t, "open", state)
	})

	t.Run("revokeOffer refuses an ordinary invitation", func(t *testing.T) {
		const invite = `mutation($space:UUID!,$actor:UUID!) {
		  invite(resource:$space,input:{actors:[$actor],roles:["member"]}) { request { id } }
		}`
		var issued struct {
			Invite []struct{ Request struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, f.admin, invite, map[string]any{"space": f.space, "actor": f.outsider}, &issued))
		require.Len(t, issued.Invite, 1)
		id := issued.Invite[0].Request.ID
		require.NotEqual(t, uuid.Nil, id)
		const revoke = `mutation($id:UUID!) { revokeOffer(id:$id) { request { id } } }`
		require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, revoke, map[string]any{"id": id}, nil))
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, id).Scan(&state))
		require.Equal(t, "invited", state)
	})
	t.Run("post content document lists its offers", func(t *testing.T) {
		const nested = `query($id:UUID!) { post(id:$id) { content { ... on DocumentContent {
  document { id offers { id offerToken } }
} } } }`
		var result struct {
			Post struct {
				Content struct{ Document documentOffers }
			}
		}
		require.Empty(t, f.call(t, f.admin, nested, map[string]any{"id": f.officePost}, &result))
		document := result.Post.Content.Document
		require.Equal(t, f.office, document.ID)
		require.NotNil(t, document.Offers)
		require.Empty(t, document.Offers)
	})
}
