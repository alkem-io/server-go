package postgres

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeWebSyncScopesBeforeRoomAndTimelineReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, other := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: store}
	create := func(author, invitee uuid.UUID, direct bool) uuid.UUID {
		t.Helper()
		room, err := formation.CreateConversation(conversationCreateActor(ctx, author),
			app.CreateConversationInput{Invitees: []uuid.UUID{invitee}, Direct: direct})
		require.NoError(t, err)
		return room
	}
	direct := create(viewer, peer, true)
	group := create(viewer, peer, false)
	hidden := create(other, peer, false)
	var forum, discussion uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum'`).Scan(&forum); err != nil {
			return err
		}
		var post uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',e.id,NULL,'Native web scope fixture',p_created_by=>$1),'text'
 FROM entity e WHERE e.entity_type='forum_category' ORDER BY e.id LIMIT 1 RETURNING id`, other).Scan(&post); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Native web scope fixture',p_created_by=>$2),'comments') RETURNING id`,
			post, other).Scan(&discussion)
	}))
	post := func(scope, sender uuid.UUID, title string) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"body": title, "refs": map[string][]uuid.UUID{"actors": {sender}, "subjects": {}}})
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,1,$3 FROM attribute_type t WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`,
			scope, sender, payload)
		require.NoError(t, err)
	}
	post(direct, viewer, "Direct starts")
	post(group, peer, "Group starts")
	post(discussion, other, "Forum comment")
	post(hidden, other, "Private content")

	bound := conversationCreateActor(ctx, viewer)
	discover := func(scope []uuid.UUID) map[uuid.UUID]app.ConversationSyncRoom {
		t.Helper()
		page, err := store.ReadConversationSync(bound, app.ConversationSyncRead{ConversationRooms: scope, Limit: 2})
		require.NoError(t, err)
		found := make(map[uuid.UUID]app.ConversationSyncRoom, len(page.Rooms))
		for _, r := range page.Rooms {
			require.NotContains(t, found, r.ID)
			found[r.ID] = r
		}
		return found
	}
	_, err := store.ReadConversationSync(bound, app.ConversationSyncRead{Limit: 2})
	require.ErrorIs(t, err, domain.ErrInvalid, "a sync read names its scope: none reads the whole readable projection (#330)")

	conversations := discover([]uuid.UUID{})
	require.Len(t, conversations, 2)
	for _, id := range []uuid.UUID{direct, group} {
		require.Contains(t, conversations, id)
		require.True(t, conversations[id].IsConversation)
		require.Len(t, conversations[id].Timeline, 1)
	}

	extra := discover([]uuid.UUID{discussion, hidden, uuid.New(), direct, discussion})
	require.Len(t, extra, 3)
	require.Equal(t, conversations[direct], extra[direct])
	require.Equal(t, conversations[group], extra[group])
	require.NotContains(t, extra, hidden)
	require.Len(t, extra[discussion].Timeline, 1)
	require.JSONEq(t, string(discover([]uuid.UUID{discussion})[discussion].Timeline[0].Payload), string(extra[discussion].Timeline[0].Payload))
}
