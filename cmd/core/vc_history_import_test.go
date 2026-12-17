package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestVCInvocationHistoryOriginalSender(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, _ := convOtherActor(t, pool, "edit-reader", "Reader")
	peer, _ := convOtherActor(t, pool, "edit-author", "Author")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	original := convImportedText(t, pool, room, peer, 10, "Original")
	for i, edit := range []struct {
		sender uuid.UUID
		body   string
	}{{peer, "Correct author"}, {user, "Other person's edit"}} {
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
 SELECT $1,$2,id,$3,$4,'replace',jsonb_build_object('body',$5::text)
 FROM attribute_type WHERE namespace='native' AND name='replace'`,
			room, 20+i, edit.sender, original, edit.body)
		require.NoError(t, err)
	}
	question := convImportedText(t, pool, room, user, 30, "Continue our discussion.")
	service, _, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, postgres.QueryTracer(false))
	payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
	require.NoError(t, err)
	require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
	ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
	for _, name := range []string{"first", "retry"} {
		t.Run(name, func(t *testing.T) {
			input := testVCInvocationInput(t, service, ref)
			require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "Correct author"}}, input.History)
		})
	}
}

func TestVCInvocationHistoryImportedChronology(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, _ := convOtherActor(t, pool, "import-reader", "Reader")
	peer, _ := convOtherActor(t, pool, "import-author", "Author")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	ids := matrixclient.MatrixIDs{Server: "matrix.test"}
	service, store, _ := testVCInvocationService(t, pool, ids, postgres.QueryTracer(false))
	native := store.NativeMessageWriter(matrixclient.Envelopes{IDs: ids})
	userCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: user, Effective: user}), app.MessageIdentity{
		Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession, DeviceID: "HISTORY-IMPORT",
	})
	// The importer stores source time in created_at and causal room order in
	// origin_server_ts. They can differ when a source clock runs ahead.
	imported := func(source, order int64, target *uuid.UUID, body string) uuid.UUID {
		t.Helper()
		kind := "text"
		if target != nil {
			kind = "replace"
		}
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload,created_at)
 SELECT $1,$2,id,$3,$4,CASE WHEN $4::uuid IS NOT NULL THEN 'replace' END,
 jsonb_build_object('body',$5::text),to_timestamp($6::bigint/1000.0)
 FROM attribute_type WHERE namespace='native' AND name=$7 RETURNING id`, room, order, peer, target, body, source, kind).Scan(&id))
		return id
	}
	now := time.Now().UnixMilli()
	near := imported(now-9000, now-9000, nil, "Early version")
	skewed := imported(now+180000, now+180000, nil, "Skewed text")
	imported(now+181000, now+181000, &skewed, "Skewed correction")
	imported(now+182000, now+182000, &near, "Later source correction")
	// Source time may move backwards while the importer advances native order.
	imported(now+179000, now+183000, nil, "Later native turn")
	question := func(transaction string) app.VCInvocationRef {
		t.Helper()
		written, err := native.WriteNativeMessage(userCtx, app.NativeMessageCommand{Send: &app.SendMessageInput{
			RoomID: room, TransactionID: transaction, Body: "Continue our discussion."}})
		require.NoError(t, err)
		require.NotNil(t, written.RecordID)
		var event app.OutboxMessage
		require.NoError(t, pool.QueryRow(ctx, `SELECT kind,payload,created_at FROM outbox
 WHERE aggregate_id=$1 AND kind='chat.message.changed.v1' AND payload->>'message_id'=$2`, room, written.RecordID.String()).Scan(&event.Kind, &event.Payload, &event.CreatedAt))
		require.NoError(t, service.Handle(ctx, event))
		return app.VCInvocationRef{InvocationID: app.VCInvocationID(*written.RecordID, vc), MessageID: *written.RecordID}
	}
	ref := question("first-question")
	// A later writer cannot join history by backdating its native order, even
	// when its source clock is still ahead of the question's insertion time.
	imported(now+182500, now+182500, nil, "Late imported turn")
	imported(now+182600, now+182600, &near, "Late imported correction")
	for i, kind := range []string{"text", "replace"} {
		var target *uuid.UUID
		if kind == "replace" {
			target = &near
		}
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
 SELECT $1,$2,id,$3,$4,CASE WHEN $4::uuid IS NOT NULL THEN 'replace' END,'{"body":"Late live write"}'
 FROM attribute_type WHERE namespace='native' AND name=$5`, room, now+182700+int64(i), peer, target, kind)
		require.NoError(t, err)
	}
	_, err := native.WriteNativeMessage(userCtx, app.NativeMessageCommand{Send: &app.SendMessageInput{
		RoomID: room, TransactionID: "future-turn", Body: "Future native turn"}})
	require.NoError(t, err)
	for _, name := range []string{"first", "retry"} {
		t.Run(name, func(t *testing.T) {
			input := testVCInvocationInput(t, service, ref)
			require.Equal(t, []app.VCHistoryTurn{
				{Role: "human", Content: "Later source correction"},
				{Role: "human", Content: "Skewed correction"},
				{Role: "human", Content: "Later native turn"},
			}, input.History)
		})
	}
	_, err = pool.Exec(ctx, `UPDATE room_agent SET reset_at=clock_timestamp(),external_ref=NULL WHERE room_id=$1`, room)
	require.NoError(t, err)
	fresh := testVCInvocationInput(t, service, question("reset-question"))
	require.Empty(t, fresh.History, "a reset excludes prior messages even when their source clock is ahead")
	fresh = testVCInvocationInput(t, service, question("after-reset-question"))
	require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "Continue our discussion."}}, fresh.History)
}

// A reset removes the conversation's turns in the transaction that sets its boundary. A turn imported before the
// reset, whose source clock runs ahead of it, is removed with the rest and cannot return when a later question is
// captured after its source time. The three times are set explicitly: reset, then source time, then the question.
func TestVCInvocationHistoryResetRemovesImportedTurnWithLeadingClock(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, _ := convOtherActor(t, pool, "reset-import-user", "Reset import user")
	vc := testVCInvocationPersona(t, pool, user)
	room := convRoom(t, pool, user, vc, true)
	_, err := pool.Exec(ctx, `UPDATE credential SET actor_type='virtual_contributor' WHERE resource_id=$1 AND actor_id=$2`, room, vc)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO room_agent(room_id,agent_id) VALUES($1,$2)`, room, vc)
	require.NoError(t, err)
	service, store, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, postgres.QueryTracer(false))
	// The source clock leads by an hour, far more than a reset can take.
	var source time.Time
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,created_at)
 SELECT $1,10,id,$2,'{"body":"Imported before the reset"}',clock_timestamp()+interval '1 hour'
 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING created_at`, room, user).Scan(&source))

	require.NoError(t, store.ResetConversation(app.WithActor(ctx, app.ActorContext{Requester: user, Effective: user}), room))
	var reset time.Time
	var left int
	require.NoError(t, pool.QueryRow(ctx, `SELECT b.reset_at,(SELECT count(*) FROM message m WHERE m.scope_id=b.room_id)
 FROM room_agent b WHERE b.room_id=$1`, room).Scan(&reset, &left))
	require.True(t, source.After(reset), "the imported turn's source time is later than the reset")
	require.Zero(t, left, "the reset removed the imported turn")

	// A question captured after the source time: its own time is written, not waited for.
	asked := source.Add(time.Second)
	var question uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,created_at)
 SELECT $1,20,id,$2,'{"body":"A question after the reset"}',$3 FROM attribute_type WHERE namespace='native' AND name='text'
 RETURNING id`, room, user, asked).Scan(&question))
	payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
	require.NoError(t, err)
	require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: asked}))
	input := testVCInvocationInput(t, service, app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question})
	require.Equal(t, "A question after the reset", input.Message)
	require.Empty(t, input.History)
}
