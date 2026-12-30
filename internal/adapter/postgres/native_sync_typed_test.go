package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeSyncAssemblesBoundedHeroesAndRelationBundles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, outsider := creationTestActors(t, pool)
	viewerCtx, peerCtx := conversationCreateActor(ctx, viewer), conversationCreateActor(ctx, peer)
	conversations := app.ConversationService{Rooms: store}
	group, err := conversations.CreateConversation(viewerCtx, app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	empty, err := conversations.CreateConversation(viewerCtx, app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	hidden, err := conversations.CreateConversation(peerCtx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{outsider}})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, peer, empty)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE profile SET display_name='Sync Viewer' WHERE entity_id=$1`, viewer)
	require.NoError(t, err)

	// The peer joined in the middle, and one earlier grant is already expired.
	since := time.Now().UTC().Add(-time.Hour)
	_, err = pool.Exec(ctx, `UPDATE credential SET created_at=$3 WHERE actor_id=$1 AND resource_id=$2`, peer, group, since.Add(2*time.Minute))
	require.NoError(t, err)
	want := make([]app.ConversationHero, 7)
	want[2] = app.ConversationHero{ActorID: peer, DisplayName: "Conversation Member"}
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for i := len(want) - 1; i >= 0; i-- {
			if i == 2 {
				continue
			}
			member, err := formationActorFixture(ctx, tx)
			if err != nil {
				return err
			}
			name := fmt.Sprintf("Sync member %d", i)
			want[i] = app.ConversationHero{ActorID: member, DisplayName: name}
			if _, err := tx.Exec(ctx, `UPDATE profile SET display_name=$2 WHERE entity_id=$1`, member, name); err != nil {
				return err
			}
			var expires *time.Time
			if i == 0 {
				expires = &since
			}
			if _, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,created_at,expires_at) VALUES($1,$2,'member',$3,$4)`,
				member, group, since.Add(time.Duration(i)*time.Minute), expires); err != nil {
				return err
			}
		}
		return nil
	}))
	want = want[1:6]

	envelopes := matrixclient.Envelopes{IDs: matrixclient.MatrixIDs{Server: "platform.test"}}
	writer := app.NativeMessageService{Repository: store.NativeMessageWriter(envelopes)}
	root, err := writer.Send(peerCtx, app.SendMessageInput{RoomID: group, Body: "Root", TransactionID: "root"})
	require.NoError(t, err)
	reply, err := writer.Send(viewerCtx, app.SendMessageInput{
		RoomID: group, Body: "Reply", ThreadRoot: root.RecordID, TransactionID: "thread",
	})
	require.NoError(t, err)
	_, err = writer.AddReaction(viewerCtx, app.AddReactionInput{RoomID: group, MessageID: *root.RecordID, Key: "first", TransactionID: "first"})
	require.NoError(t, err)
	_, err = writer.AddReaction(peerCtx, app.AddReactionInput{RoomID: group, MessageID: *root.RecordID, Key: "first", TransactionID: "first"})
	require.NoError(t, err)
	_, err = writer.AddReaction(peerCtx, app.AddReactionInput{RoomID: group, MessageID: *root.RecordID, Key: "second", TransactionID: "second"})
	require.NoError(t, err)

	trace := &profileTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	read := registeredStore(t, pgscope.New(traced))
	trace.names = nil
	page, err := read.ReadConversationSync(viewerCtx, app.ConversationSyncRead{Limit: 20, ConversationRooms: []uuid.UUID{}})
	require.NoError(t, err)
	rooms := make(map[uuid.UUID]app.ConversationSyncRoom)
	for _, room := range page.Rooms {
		require.NotContains(t, rooms, room.ID)
		rooms[room.ID] = room
	}
	require.NotContains(t, rooms, hidden, "a conversation summary never widens room READ")
	require.Contains(t, rooms, empty)
	require.Empty(t, rooms[empty].Heroes)
	require.Zero(t, rooms[empty].Others)
	joined := rooms[group]
	require.Equal(t, "Sync Viewer", joined.ViewerName)
	require.EqualValues(t, 6, joined.Others)
	require.Equal(t, want, joined.Heroes)
	require.Len(t, joined.Timeline, 5)
	rootRead := joined.Timeline[4]
	require.Equal(t, *root.RecordID, rootRead.ID)
	require.Equal(t, []app.MessageReactionSummary{{Key: "first", Count: 2, Mine: true}, {Key: "second", Count: 1}}, rootRead.Annotations)
	require.NotNil(t, rootRead.Thread)
	require.Equal(t, *reply.RecordID, rootRead.Thread.Latest.ID)
	require.Equal(t, 1, rootRead.Thread.Count)
	require.True(t, rootRead.Thread.Participated)
	require.Equal(t, 1, countReadQuery(trace.names, "NativeSyncConversationRooms"))
	require.Equal(t, 1, countReadQuery(trace.names, "NativeSyncRelationBundles"))
	require.Equal(t, 2, countReadQuery(trace.names, "NativeSyncConversationTimeline"), "one room batch and one latest-reply fetch")
}

func countReadQuery(names []string, query string) int {
	count := 0
	for _, name := range names {
		if name == query {
			count++
		}
	}
	return count
}
