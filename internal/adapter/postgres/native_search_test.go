package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeSearchReadsByMessageAndContextKeys(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	actor, peer, _ := creationTestActors(t, pool)
	ctx := conversationCreateActor(t.Context(), actor)
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(ctx, app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	var keys []uuid.UUID
	for at := int64(1); at <= 3; at++ {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,'{"body":"search proof","refs":{"actors":[],"subjects":[]}}'::jsonb
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, at, actor).Scan(&id))
		keys = append(keys, id)
	}

	rank, err := store.SearchMessageIDsAfter(ctx, uuid.Nil, 3)
	require.NoError(t, err)
	require.ElementsMatch(t, keys, rank)
	current, err := store.SearchMessages(ctx, []uuid.UUID{keys[1], uuid.New()})
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.Equal(t, keys[1], current[0].RevisionID)
	contexts, err := store.SearchMessageContexts(ctx, current, 1, 1)
	require.NoError(t, err)
	page := contexts[keys[1]]
	require.Len(t, page.Before, 1)
	require.Len(t, page.After, 1)
	require.Equal(t, keys[0], page.Before[0].Original.ID)
	require.Equal(t, keys[2], page.After[0].Original.ID)
}
