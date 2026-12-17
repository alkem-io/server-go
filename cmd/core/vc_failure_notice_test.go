package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

const expectedVCNotice = "I couldn't answer this time. Try again. If this continues, ask my manager to check my settings and refresh my knowledge."

func TestVCReplyFailureNotice(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, subject := convOtherActor(t, pool, "vc-notice-user", "Notice user")
	peer, _ := convOtherActor(t, pool, "vc-notice-peer", "Notice peer")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{"uploader": {Subject: subject, RequesterID: user, EffectiveID: user, DeviceID: "VC-NOTICE"}})
	service, _, _ := testVCInvocationService(t, pool, stack.ids, postgres.QueryTracer(false))
	send := func(tx, body string) (string, app.VCInvocationRef) {
		t.Helper()
		content, err := json.Marshal(map[string]string{"msgtype": "m.text", "body": body})
		require.NoError(t, err)
		event := stack.send(t, room, tx, content, http.StatusOK)
		id, err := matrixclient.ParseEvent(event)
		require.NoError(t, err)
		fact, err := json.Marshal(app.VCMessageFact{Operation: "sent", RoomID: room, MessageID: id, MentionedActorIDs: []uuid.UUID{vc}})
		require.NoError(t, err)
		require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: fact, CreatedAt: time.Now()}))
		return event, app.VCInvocationRef{InvocationID: app.VCInvocationID(id, vc), MessageID: id}
	}
	first, ref := send("ask", "What is the plan?")
	require.Equal(t, "What is the plan?", testVCInvocationInput(t, service, ref).Message)
	failed := app.VCCompletion{VCInvocationRef: ref, Version: 1, Failed: true, Body: "private worker response", ExternalRef: "sensitive diagnostic"}
	for range 2 {
		require.NoError(t, service.Complete(ctx, failed))
	}
	var result []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM outbox WHERE kind='ai.result.v1' AND aggregate_id=$1`, room).Scan(&result))
	require.NotContains(t, string(result), failed.Body)
	require.NotContains(t, string(result), failed.ExternalRef)
	// Replay a mismatched success and the actual failure twice. Only a
	// failure notice can be delivered for this terminal query.
	other := failed
	other.Failed = false
	wrong, err := json.Marshal(other)
	require.NoError(t, err)
	require.NoError(t, service.Handle(ctx, app.OutboxMessage{Kind: app.VCResultKind, Payload: wrong}))
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND sender_id=$2`, room, vc).Scan(&count))
	require.Zero(t, count)
	for range 2 {
		require.NoError(t, service.Handle(ctx, app.OutboxMessage{Kind: app.VCResultKind, Payload: result}))
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1 AND sender_id=$2`, room, vc).Scan(&count))
	require.Equal(t, 1, count, "a failed question must receive one safe notice")
	testVCInvocationReply(t, pool, stack, room, vc, first, expectedVCNotice)
	var status string
	var unchanged bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT i.status,b.external_ref IS NULL FROM ai_invocation i JOIN room_agent b ON b.room_id=i.target_id WHERE i.id=$1`, ref.InvocationID).Scan(&status, &unchanged))
	require.Equal(t, "failed", status)
	require.True(t, unchanged)
	send("same-text", expectedVCNotice)
	_, next := send("follow-up", "Now what?")
	history := testVCInvocationInput(t, service, next).History
	require.Equal(t, []app.VCHistoryTurn{{Role: "human", Content: "What is the plan?"}, {Role: "human", Content: expectedVCNotice}}, history)
}
