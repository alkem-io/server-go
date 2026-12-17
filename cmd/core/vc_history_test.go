package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestVCInvocationHistoryIsolation(t *testing.T) {
	for _, mode := range []string{"direct", "group", "comments"} {
		t.Run(mode, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			ctx := t.Context()
			user, _ := convOtherActor(t, pool, "history-user", "History user")
			peer, _ := convOtherActor(t, pool, "history-peer", "History peer")
			var room, vc uuid.UUID
			if mode == "comments" {
				f := documentFixtureWithPool(t, pool, false)
				post := countPost(t, f, f.space, f.admin, "text", nil)
				require.NoError(t, pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, post, f.admin).Scan(&room))
				vc = testVCInvocationPersona(t, pool, user)
				_, err := pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')", vc, f.space)
				require.NoError(t, err)
				user = f.member
			} else {
				room = convRoom(t, pool, user, peer, mode == "direct")
				vc = testVCInvocationAgent(t, pool, user, room)
			}
			insert := func(at int64, actor uuid.UUID, body string, root, owner *uuid.UUID) uuid.UUID {
				t.Helper()
				var id uuid.UUID
				require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,reply_root_id,owner_actor_id)
     SELECT $1,$2,id,$3,jsonb_build_object('body',$4::text),$5,$6 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id`, room, at*10, actor, body, root, owner).Scan(&id))
				return id
			}
			root := insert(1, user, "chain root", nil, nil)
			var chain *uuid.UUID
			if mode == "comments" {
				chain = &root
			}
			var edited uuid.UUID
			for i := int64(2); i <= 26; i++ {
				actor := user
				if i%2 == 0 {
					actor = vc
				}
				id := insert(i, actor, fmt.Sprintf("turn %d", i), chain, nil)
				if i == 10 {
					edited = id
				}
			}
			insert(27, user, "owner only", chain, &user)
			redacted := insert(28, user, "redacted", chain, nil)
			_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
    SELECT $1,290,id,$2,$3,'redaction','{}' FROM attribute_type WHERE namespace='native' AND name='redaction'`, room, user, redacted)
			require.NoError(t, err)
			if mode == "comments" {
				insert(30, user, "unrelated chain", nil, nil)
			}
			replace := func(at int64, body string, owner *uuid.UUID) uuid.UUID {
				t.Helper()
				var id uuid.UUID
				require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload,owner_actor_id)
 SELECT $1,$2,id,$3,$4,'replace',jsonb_build_object('body',$5::text),$6 FROM attribute_type WHERE namespace='native' AND name='replace' RETURNING id`, room, at, vc, edited, body, owner).Scan(&id))
				return id
			}
			replace(271, "corrected turn 10", nil)
			removedEdit := replace(281, "redacted correction", nil)
			_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
 SELECT $1,291,id,$2,$3,'redaction','{}' FROM attribute_type WHERE namespace='native' AND name='redaction'`, room, vc, removedEdit)
			require.NoError(t, err)
			replace(301, "private correction", &vc)
			replace(321, "future correction", nil)
			question := insert(31, user, "current question", chain, nil)
			replace(308, "correction committed after question insertion", nil)
			_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,reply_root_id)
 SELECT $1,307,id,$2,'{"body":"backdated turn committed after question insertion"}',$3
 FROM attribute_type WHERE namespace='native' AND name='text'`, room, user, chain)
			require.NoError(t, err)
			insert(32, peer, "future turn", chain, nil)
			foreign := convRoom(t, pool, user, peer, false)
			convImportedText(t, pool, foreign, user, 1, "another room")
			service, _, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, postgres.QueryTracer(false))
			payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
			require.NoError(t, err)
			require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
			ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
			replace(309, "correction committed after admission", nil)
			input := testVCInvocationInput(t, service, ref)
			require.Equal(t, "current question", input.Message)
			require.Len(t, input.History, 20)
			for i, turn := range input.History {
				at := i + 7
				role := "human"
				if at%2 == 0 {
					role = "assistant"
				}
				content := fmt.Sprintf("turn %d", at)
				if at == 10 {
					content = "corrected turn 10"
				}
				require.Equal(t, app.VCHistoryTurn{Role: role, Content: content}, turn)
			}
			retry, err := service.Input(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, input.History, retry.History)
			if mode != "comments" {
				_, err = pool.Exec(ctx, `UPDATE room_agent SET reset_at=clock_timestamp(),external_ref=NULL WHERE room_id=$1`, room)
				require.NoError(t, err)
				_, err = service.Input(ctx, ref)
				require.ErrorIs(t, err, domain.ErrNotFound)
				next := insert(33, user, "after reset", nil, nil)
				payload, err = json.Marshal(app.VCMessageFact{RoomID: room, MessageID: next, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
				require.NoError(t, err)
				require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
				fresh := testVCInvocationInput(t, service, app.VCInvocationRef{InvocationID: app.VCInvocationID(next, vc), MessageID: next})
				require.Empty(t, fresh.History)
			}
		})
	}
}

// The history window is the room's 2,000 newest rows of any kind before the question.
func TestVCInvocationHistoryCandidateWindow(t *testing.T) {
	for _, mode := range []string{"direct", "group"} {
		for _, tc := range []struct {
			name     string
			redacted int
			markers  int
			turns    int
		}{
			// Each redacted turn is two rows: the message and its redaction event.
			{name: "within window", redacted: 990, turns: 20},
			{name: "beyond window", redacted: 1001, turns: 0},
			// Thirty people reading along leave about ninety read markers after every message.
			{name: "read markers", markers: 1800, turns: 20},
			{name: "read markers beyond window", markers: 2000, turns: 0},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				pool := testkit.RegistryDatabase(t)
				ctx := t.Context()
				user, _ := convOtherActor(t, pool, "window-user-"+uuid.NewString(), "Window user")
				peer, _ := convOtherActor(t, pool, "window-peer-"+uuid.NewString(), "Window peer")
				room := convRoom(t, pool, user, peer, mode == "direct")
				vc := testVCInvocationAgent(t, pool, user, room)
				insert := func(at int64, body string) uuid.UUID {
					t.Helper()
					var id uuid.UUID
					require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,jsonb_build_object('body',$4::text)
 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id`, room, at, user, body).Scan(&id))
					return id
				}
				var last uuid.UUID
				for i := int64(1); i <= 20; i++ {
					last = insert(100+i, fmt.Sprintf("turn %d", i))
				}
				_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,1000+g*2,t.id,$2,'{"body":"redacted turn"}' FROM generate_series(0,$3::int-1) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='text'`, room, user, tc.redacted)
				require.NoError(t, err)
				_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
 SELECT m.scope_id,m.origin_server_ts+1,t.id,$2,m.id,'redaction','{}' FROM message m
 CROSS JOIN attribute_type t WHERE m.scope_id=$1 AND m.origin_server_ts>=1000 AND t.namespace='native' AND t.name='redaction'`, room, user)
				require.NoError(t, err)
				// A read marker is a stored row of the room, pointing at the message it marks as read.
				_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,state_key,relation_id,relation_kind,payload)
 SELECT $1,5000+g,t.id,$2,'reader-'||g,$3,'receipt','{}' FROM generate_series(0,$4::int-1) g
 CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.name='receipt'`, room, peer, last, tc.markers)
				require.NoError(t, err)
				question := insert(10000, "current question")
				service, _, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, postgres.QueryTracer(false))
				payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
				require.NoError(t, err)
				require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
				input := testVCInvocationInput(t, service, app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question})
				require.Equal(t, "current question", input.Message)
				// An empty history is left out of the engine input, so it reads back as no turns at all.
				var want []app.VCHistoryTurn
				for i := 1; i <= tc.turns; i++ {
					want = append(want, app.VCHistoryTurn{Role: "human", Content: fmt.Sprintf("turn %d", i)})
				}
				require.Equal(t, want, input.History)
			})
		}
	}
}

func TestVCInvocationHistoryConcurrentPrecedingWrite(t *testing.T) {
	for _, mode := range []string{"turn", "edit"} {
		t.Run(mode, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			ctx := t.Context()
			user, _ := convOtherActor(t, pool, "capture-user", "Capture user")
			peer, _ := convOtherActor(t, pool, "capture-peer", "Capture peer")
			room := convRoom(t, pool, user, peer, false)
			vc := testVCInvocationAgent(t, pool, user, room)
			ids := matrixclient.MatrixIDs{Server: "matrix.test"}
			service, store, _ := testVCInvocationService(t, pool, ids, postgres.QueryTracer(false))
			peerCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: peer, Effective: peer}), app.MessageIdentity{
				Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession, DeviceID: "HISTORY-PEER",
			})
			writer := store.NativeMessageWriter(matrixclient.Envelopes{IDs: ids})
			prior, err := writer.WriteNativeMessage(peerCtx, app.NativeMessageCommand{Send: &app.SendMessageInput{
				RoomID: room, TransactionID: "prior", Body: "Original turn",
			}})
			require.NoError(t, err)
			require.NotNil(t, prior.RecordID)
			var preceding app.MessageWriteResult
			tracer := vcBeforeMessageInsert{QueryTracer: postgres.QueryTracer(false), before: func() {
				command := app.NativeMessageCommand{Send: &app.SendMessageInput{
					RoomID: room, TransactionID: "preceding", Body: "Concurrent turn",
				}}
				if mode == "edit" {
					command = app.NativeMessageCommand{Edit: &app.EditMessageInput{
						RoomID: room, MessageID: *prior.RecordID, TransactionID: "preceding-edit", Body: "Concurrent correction",
					}}
				}
				preceding, err = writer.WriteNativeMessage(peerCtx, command)
				require.NoError(t, err)
			}}
			_, questionStore, _ := testVCInvocationService(t, pool, ids, tracer)
			userCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: user, Effective: user}), app.MessageIdentity{
				Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession, DeviceID: "HISTORY-USER",
			})
			question, err := questionStore.NativeMessageWriter(matrixclient.Envelopes{IDs: ids}).WriteNativeMessage(userCtx, app.NativeMessageCommand{Send: &app.SendMessageInput{
				RoomID: room, TransactionID: "question", Body: "Follow up",
			}})
			require.NoError(t, err)
			require.NotNil(t, question.RecordID)
			require.NotNil(t, preceding.RecordID)
			var event app.OutboxMessage
			require.NoError(t, pool.QueryRow(ctx, `SELECT kind,payload,created_at FROM outbox
 WHERE aggregate_id=$1 AND kind='chat.message.changed.v1' AND payload->>'message_id'=$2`, room, question.RecordID.String()).Scan(&event.Kind, &event.Payload, &event.CreatedAt))
			var precedingAt, questionAt time.Time
			require.NoError(t, pool.QueryRow(ctx, `SELECT created_at FROM message WHERE id=$1`, preceding.RecordID).Scan(&precedingAt))
			require.NoError(t, pool.QueryRow(ctx, `SELECT created_at FROM message WHERE id=$1`, *question.RecordID).Scan(&questionAt))
			require.True(t, event.CreatedAt.Before(precedingAt), "the concurrent write commits after the question transaction starts")
			require.True(t, precedingAt.Before(questionAt), "the concurrent write precedes question insertion")
			require.NoError(t, service.Handle(ctx, event))
			ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(*question.RecordID, vc), MessageID: *question.RecordID}
			want := []app.VCHistoryTurn{{Role: "human", Content: "Original turn"}, {Role: "human", Content: "Concurrent turn"}}
			if mode == "edit" {
				want = []app.VCHistoryTurn{{Role: "human", Content: "Concurrent correction"}}
			}
			for range 2 {
				input, err := service.Input(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, want, input.History)
			}
		})
	}
}

func TestVCInvocationHistoryRetainsParkedAssistantRole(t *testing.T) {
	for _, mode := range []string{"group", "comments"} {
		t.Run(mode, func(t *testing.T) {
			pool := testkit.RegistryDatabase(t)
			ctx := t.Context()
			owner, _ := convOtherActor(t, pool, "parked-history-owner", "Parked history owner")
			peer, _ := convOtherActor(t, pool, "parked-history-peer", "Parked history peer")
			user := owner
			room := convRoom(t, pool, owner, peer, false)
			vc := testVCInvocationPersona(t, pool, owner)
			if mode == "comments" {
				f := documentFixtureWithPool(t, pool, false)
				post := countPost(t, f, f.space, f.admin, "text", nil)
				require.NoError(t, pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, post, f.admin).Scan(&room))
				_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, f.space)
				require.NoError(t, err)
				user = f.member
			} else {
				_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, vc, room)
				require.NoError(t, err)
			}
			priorVC := testVCInvocationPersona(t, pool, owner)
			var prior, question uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,1,id,$2,'{"body":"Retained answer"}' FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id`, room, priorVC).Scan(&prior))
			service, store, _ := testVCInvocationService(t, pool, matrixclient.MatrixIDs{Server: "matrix.test"}, postgres.QueryTracer(false))
			_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,id,'admin' FROM entity WHERE parent_id=$1 AND entity_type='account' ON CONFLICT DO NOTHING`, owner)
			require.NoError(t, err)
			ownerCtx := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
			require.NoError(t, (&app.ActorLifecycle{Repository: store}).Park(ownerCtx, priorVC, app.ParkActorRequest{Mode: app.ParkKept}))
			var original string
			require.NoError(t, pool.QueryRow(ctx, `SELECT p.parked_from FROM parked_actor p JOIN entity e USING(id)
 WHERE p.id=$1 AND e.entity_type='parked_actor' AND p.mode='kept'`, priorVC).Scan(&original))
			require.Equal(t, "virtual_contributor", original)
			var chain *uuid.UUID
			if mode == "comments" {
				chain = &prior
			}
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload,reply_root_id)
 SELECT $1,2,id,$2,'{"body":"Follow up"}',$3 FROM attribute_type WHERE namespace='native' AND name='text' RETURNING id`, room, user, chain).Scan(&question))
			payload, err := json.Marshal(app.VCMessageFact{RoomID: room, MessageID: question, Operation: "sent", MentionedActorIDs: []uuid.UUID{vc}})
			require.NoError(t, err)
			require.NoError(t, service.Handle(ctx, app.OutboxMessage{Payload: payload, CreatedAt: time.Now()}))
			ref := app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question}
			for range 2 {
				input, err := service.Input(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, []app.VCHistoryTurn{{Role: "assistant", Content: "Retained answer"}}, input.History)
			}
		})
	}
}

func TestVCInvocationHistoryMediaCaption(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, subject := convOtherActor(t, pool, "caption-user", "Caption user")
	peer, _ := convOtherActor(t, pool, "caption-peer", "Caption peer")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: user, EffectiveID: user, DeviceID: "HISTORY-CAPTION"},
	})
	service, _, _ := testVCInvocationService(t, pool, stack.ids, postgres.QueryTracer(false))
	upload := stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename=brief.pdf",
		"uploader", "application/pdf", []byte("%PDF-1.7\nProject brief"), http.StatusOK)
	content := fmt.Appendf(nil, `{"msgtype":"m.file","body":"My project is ORION-173","filename":"brief.pdf","url":%q,"m.mentions":{"user_ids":[%q]}}`,
		mediaStackField(t, upload, "content_uri"), stack.ids.User(vc))
	caption, err := matrixclient.ParseEvent(stack.send(t, room, "caption", content, http.StatusOK))
	require.NoError(t, err)
	admit := func(message uuid.UUID) app.VCInvocationRef {
		t.Helper()
		var event app.OutboxMessage
		require.NoError(t, pool.QueryRow(ctx, `SELECT kind,payload,created_at FROM outbox
 WHERE aggregate_id=$1 AND kind='chat.message.changed.v1' AND payload->>'message_id'=$2`, room, message.String()).Scan(&event.Kind, &event.Payload, &event.CreatedAt))
		require.NoError(t, service.Handle(ctx, event))
		return app.VCInvocationRef{InvocationID: app.VCInvocationID(message, vc), MessageID: message}
	}
	first := admit(caption)
	input := testVCInvocationInput(t, service, first)
	require.Equal(t, "My project is ORION-173", input.Message)
	require.Empty(t, input.History)
	require.NoError(t, service.Complete(ctx, app.VCCompletion{VCInvocationRef: first, Version: 1, Body: "Let's discuss your project."}))
	var result app.OutboxMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT kind,payload,created_at FROM outbox
 WHERE aggregate_id=$1 AND kind=$2 AND payload->>'invocation_id'=$3`, room, app.VCResultKind, first.InvocationID.String()).Scan(&result.Kind, &result.Payload, &result.CreatedAt))
	require.NoError(t, service.Handle(ctx, result))
	question, err := matrixclient.ParseEvent(stack.send(t, room, "caption-follow-up",
		[]byte(`{"msgtype":"m.text","body":"Which project did I name?"}`), http.StatusOK))
	require.NoError(t, err)
	ref := admit(question)
	for range 2 {
		input = testVCInvocationInput(t, service, ref)
		require.Equal(t, "Which project did I name?", input.Message)
		require.Equal(t, []app.VCHistoryTurn{
			{Role: "human", Content: "My project is ORION-173"},
			{Role: "assistant", Content: "Let's discuss your project."},
		}, input.History)
	}
}

// History carries the plain text of a turn whatever else the client sent with it: the HTML form of a message or
// of a caption, the emote or notice type, and content Core only keeps for other clients are not sent to the engine.
func TestVCInvocationHistorySendsPlainTextOfFormattedContent(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, subject := convOtherActor(t, pool, "format-user", "Format user")
	peer, _ := convOtherActor(t, pool, "format-peer", "Format peer")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: user, EffectiveID: user, DeviceID: "HISTORY-FORMAT"},
	})
	service, _, _ := testVCInvocationService(t, pool, stack.ids, postgres.QueryTracer(false))
	upload := stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename=plan.pdf",
		"uploader", "application/pdf", []byte("%PDF-1.7\nPlan"), http.StatusOK)
	for i, content := range [][]byte{
		[]byte(`{"msgtype":"m.text","body":"The budget is firm","format":"org.matrix.custom.html","formatted_body":"The budget is <strong>firm</strong>","m.url_previews":[{"og:title":"Preview only"}]}`),
		[]byte(`{"msgtype":"m.emote","body":"nods at the plan"}`),
		[]byte(`{"msgtype":"m.notice","body":"The meeting moved to Tuesday"}`),
		fmt.Appendf(nil, `{"msgtype":"m.file","body":"The signed plan","filename":"plan.pdf","format":"org.matrix.custom.html","formatted_body":"The <em>signed</em> plan","url":%q}`,
			mediaStackField(t, upload, "content_uri")),
	} {
		stack.send(t, room, fmt.Sprintf("format-%d", i), content, http.StatusOK)
	}
	question, err := matrixclient.ParseEvent(stack.send(t, room, "format-question",
		fmt.Appendf(nil, `{"msgtype":"m.text","body":"What did I say?","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(vc)), http.StatusOK))
	require.NoError(t, err)
	var event app.OutboxMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT kind,payload,created_at FROM outbox
 WHERE aggregate_id=$1 AND kind='chat.message.changed.v1' AND payload->>'message_id'=$2`, room, question.String()).Scan(&event.Kind, &event.Payload, &event.CreatedAt))
	require.NoError(t, service.Handle(ctx, event))
	input := testVCInvocationInput(t, service, app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question})
	require.Equal(t, "What did I say?", input.Message)
	require.Equal(t, []app.VCHistoryTurn{
		{Role: "human", Content: "The budget is firm"},
		{Role: "human", Content: "nods at the plan"},
		{Role: "human", Content: "The meeting moved to Tuesday"},
		{Role: "human", Content: "The signed plan"},
	}, input.History)
	// The stored rows do hold what history leaves out.
	var kept int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE scope_id=$1
 AND (payload ? 'formatted_body' OR payload ? 'extra' OR payload ? 'text_type')`, room).Scan(&kept))
	require.Equal(t, 4, kept)
}

// An attachment is a turn only when it carries a caption. A client sends a caption as the body beside the file
// name; without a separate file name, or when the two are equal, the body is the file name and is not sent.
func TestVCInvocationHistorySendsCaptionsNotFileNames(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user, subject := convOtherActor(t, pool, "attach-user", "Attach user")
	peer, _ := convOtherActor(t, pool, "attach-peer", "Attach peer")
	room := convRoom(t, pool, user, peer, false)
	vc := testVCInvocationAgent(t, pool, user, room)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: user, EffectiveID: user, DeviceID: "HISTORY-ATTACH"},
	})
	service, _, _ := testVCInvocationService(t, pool, stack.ids, postgres.QueryTracer(false))
	for i, attachment := range []string{
		// The platform's own client: the typed text as body, empty without a caption, and always the file name.
		`"body":"","filename":"notes.pdf"`,
		`"body":"The signed contract","filename":"contract.pdf"`,
		// A stock client without a caption: the file name as body, with or without repeating it.
		`"body":"photo.jpg"`,
		`"body":"scan.pdf","filename":"scan.pdf"`,
		// A stock client with a caption.
		`"body":"Minutes of the kickoff","filename":"minutes.pdf"`,
	} {
		upload := stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename=upload.pdf",
			"uploader", "application/pdf", fmt.Appendf(nil, "%%PDF-1.7\nAttachment %d", i), http.StatusOK)
		stack.send(t, room, fmt.Sprintf("attach-%d", i),
			fmt.Appendf(nil, `{"msgtype":"m.file",%s,"url":%q}`, attachment, mediaStackField(t, upload, "content_uri")), http.StatusOK)
	}
	question, err := matrixclient.ParseEvent(stack.send(t, room, "attach-question",
		fmt.Appendf(nil, `{"msgtype":"m.text","body":"What did I attach?","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(vc)), http.StatusOK))
	require.NoError(t, err)
	var event app.OutboxMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT kind,payload,created_at FROM outbox
 WHERE aggregate_id=$1 AND kind='chat.message.changed.v1' AND payload->>'message_id'=$2`, room, question.String()).Scan(&event.Kind, &event.Payload, &event.CreatedAt))
	require.NoError(t, service.Handle(ctx, event))
	input := testVCInvocationInput(t, service, app.VCInvocationRef{InvocationID: app.VCInvocationID(question, vc), MessageID: question})
	require.Equal(t, "What did I attach?", input.Message)
	require.Equal(t, []app.VCHistoryTurn{
		{Role: "human", Content: "The signed contract"},
		{Role: "human", Content: "Minutes of the kickoff"},
	}, input.History)
}
