package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Intake reads a chat message's recipients and their routes each as one set, under this package's plan guard (#450):
// a group message mentioning three members and an outsider reaches each member once, the sender and the outsider, who
// cannot read the room, not at all. The route walk over several entities ends at the self-parented platform and reads
// a shared ancestor once.
func TestNotificationIntakeReadsRecipientsAsOneSet(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	worker, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	sender, first, second := creationTestActors(t, pool)
	_, third, outsider := creationTestActors(t, pool)
	members := []uuid.UUID{first, second, third}
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, sender),
		app.CreateConversationInput{Invitees: members})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
		SELECT member.id,t.id,'intake-plan-'||member.id,'active',now() FROM unnest($1::uuid[]) member(id)
		JOIN attribute_type t ON t.namespace='push' AND t.name='transport.webpush'`, members)
	require.NoError(t, err)
	writer := app.NativeMessageService{Repository: store.NativeMessageWriter(matrixclient.Envelopes{IDs: matrixclient.MatrixIDs{Server: "intake.test"}})}
	_, err = writer.Send(conversationCreateActor(ctx, sender), app.SendMessageInput{RoomID: room, Body: "hello all",
		Mentions: &app.MessageMentions{ActorIDs: append([]uuid.UUID{outsider}, members...)}, TransactionID: uuid.NewString()})
	require.NoError(t, err)
	var outbox int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT max(id) FROM outbox WHERE kind=$1 AND aggregate_id=$2`, kind.ChatNotificationSourceKind, room).Scan(&outbox))
	_, err = store.MaterializeNotification(app.WithActor(ctx, app.ActorContext{Requester: worker, Effective: worker}), outbox, "https://platform.test")
	require.NoError(t, err)
	pushes := map[uuid.UUID]int{}
	rows, err := pool.Query(ctx, `SELECT recipient_id,count(*) FILTER (WHERE purpose=$2) FROM notification_delivery WHERE outbox_id=$1 GROUP BY 1`,
		outbox, kind.ChatPusherPurpose)
	require.NoError(t, err)
	for rows.Next() {
		var recipient uuid.UUID
		var n int
		require.NoError(t, rows.Scan(&recipient, &n))
		pushes[recipient] = n
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[uuid.UUID]int{first: 1, second: 1, third: 1}, pushes, "each member once; not the sender, not the outsider")

	user := createTestUser(t, ctx, pool, "intake-plan", "intake-plan@example.test")
	var space, sub, deep, platform uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'intake-plan','Intake plan',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'intake-plan-sub','Intake plan sub',$2,NULL,$3)`,
		space, activityFacts, user.UserID).Scan(&sub))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'intake-plan-deep','Intake plan deep',$2,NULL,$3),platform_id()`,
		sub, activityFacts, user.UserID).Scan(&deep, &platform))
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	parts, err := sqlc.New(pool).NotificationRouteParts(bounded, []uuid.UUID{platform, deep, sub, first, second})
	require.NoError(t, err)
	seen := map[uuid.UUID]int{}
	for _, part := range parts {
		seen[part.ID]++
	}
	for _, id := range []uuid.UUID{deep, sub, space} {
		require.Equal(t, 1, seen[id], "each node of the walk once")
	}
}
