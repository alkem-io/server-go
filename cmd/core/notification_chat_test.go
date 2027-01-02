package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"maps"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixChatNotificationOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	const source, origin = "chat.message.changed.v1", "https://platform.test"
	pool := testkit.RegistryDatabase(t)
	sender, senderSubject := convOtherActor(t, pool, "q6-sender", "Q6 sender")
	recipient, recipientSubject := convOtherActor(t, pool, "q6-recipient", "Q6 recipient")
	stranger, _ := convOtherActor(t, pool, "q6-stranger", "Q6 stranger")
	direct, group := convRoom(t, pool, sender, recipient, true), convRoom(t, pool, sender, recipient, false)
	removedGroup, otherGroup := convRoom(t, pool, sender, recipient, false), convRoom(t, pool, sender, recipient, false)
	_, err := pool.Exec(t.Context(), `UPDATE profile SET display_name='group-conversation-2-members' WHERE entity_id=$1`, otherGroup)
	require.NoError(t, err)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader":  {Subject: senderSubject, RequesterID: sender, EffectiveID: sender, DeviceID: "Q6-SEND"},
		"recipient": {Subject: recipientSubject, RequesterID: recipient, EffectiveID: recipient, DeviceID: "Q6-READ"},
	})
	dbSource := pgscope.New(pool)
	store := postgres.NewStore(dbSource, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), dbSource, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	workerActor, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	// A shared stream can replay another fixture's facts against this database.
	broker := testBroker(t, runtimeStartupNATS(t))
	ctx, cancel := context.WithTimeout(app.WithActor(t.Context(), app.ActorContext{Requester: workerActor, Effective: workerActor}), 30*time.Second)
	defer cancel()
	channels, err := store.NotificationChannels(ctx, []string{source})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"inapp": true, "email": true, "push": true}, channels)

	logCore, logs := observer.New(zap.InfoLevel)
	worker := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: workerActor, Logger: zap.New(logCore), Origin: origin}
	consumer, err := broker.Consumer(ctx, "chat-notification-"+uuid.NewString(), []kind.Binding{{Kind: source}}, worker, store, []time.Duration{time.Second})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(ctx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	t.Cleanup(func() {
		if t.Failed() {
			for _, entry := range logs.FilterLevelExact(zap.WarnLevel).All() {
				t.Logf("%s %v", entry.Message, entry.ContextMap())
			}
		}
	})
	intake := func(room uuid.UUID) {
		t.Helper()
		_, err := store.PublishBatch(ctx, 100, broker.Publish)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var pending int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND aggregate_id=$2
				AND NOT notification_intake_complete`, source, room).Scan(&pending)
			return err == nil && pending == 0
		}, 5*time.Second, 20*time.Millisecond)
	}

	graph := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Notifications: &app.NotificationService{Repo: store.Notifications()},
			Subtree: &app.SubtreeService{Repository: store, Faces: store, Accounts: store}, Viewer: &app.ViewerService{Reader: store, Accounts: store}}},
		Directives: resolver.Directives(),
	}), false, false)
	inbox := func(actor uuid.UUID) []byte {
		t.Helper()
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}),
			http.MethodPost, "/graphql", bytes.NewBufferString(`{"query":"{notifications{edges{node{type messageText messageMediaKind payload}}} viewer{unread{notifications}}}"}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		graph.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		require.NotContains(t, response.Body.String(), `"errors"`)
		return response.Body.Bytes()
	}
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,false,true,true FROM attribute_type WHERE namespace='core' AND name='user_conversation_message_direct'`, recipient)
	require.NoError(t, err)
	// The recipient's browser takes each chat event their rules notify them of as one push, tagged by the event, and no
	// digest (the user, 2027-01-02: '"My recommendation: follow everyone else" yes'); the direct digest's push choice above
	// governs it no more.
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
		SELECT $1,id,'q6-browser','active',now() FROM attribute_type WHERE namespace='push' AND name='transport.webpush'`, recipient)
	require.NoError(t, err)
	body := []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"synthetic text","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(recipient)))
	plain := []byte(`{"msgtype":"m.text","body":"synthetic text"}`)
	directEvent := stack.send(t, direct, "q6-direct", body, http.StatusOK)
	anchor := stack.send(t, removedGroup, "q6-group-anchor", plain, http.StatusOK)
	intake(removedGroup)
	groupEvent := stack.send(t, group, "q6-group", plain, http.StatusOK)
	stack.send(t, otherGroup, "q6-other-group", plain, http.StatusOK)
	stack.redact(t, removedGroup, anchor, "q6-remove-digest-anchor")
	intake(group)
	intake(otherGroup)
	intake(removedGroup)
	require.Contains(t, string(inbox(recipient)), `"notifications":0`)
	eventPush := func(room uuid.UUID) map[string]any {
		t.Helper()
		var raw []byte
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.payload FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.recipient_id=$2 AND d.purpose=$3 AND d.channel='push'`, room, recipient, kind.ChatPusherPurpose).Scan(&raw))
		require.NotContains(t, string(raw), "synthetic text", "a push carries no message text")
		var push map[string]any
		require.NoError(t, json.Unmarshal(raw, &push))
		return push
	}
	push := eventPush(direct)
	require.Equal(t, []any{direct.String(), true}, []any{push["tag"], push["collapse"]}, "tagged and collapsed by its room")
	require.Equal(t, strings.TrimPrefix(directEvent, "$"), push["event"])
	require.Equal(t, "/?chat="+direct.String(), push["url"])
	require.Equal(t, []any{"You were mentioned", "Q6 sender mentioned you", kind.ChatMentionPurpose}, []any{push["title"], push["body"], push["purpose"]},
		"a mention labels the event's one push")
	push = eventPush(group)
	require.Equal(t, []any{group.String(), strings.TrimPrefix(groupEvent, "$")}, []any{push["tag"], push["event"]})
	require.Equal(t, []any{"Cut 1 probe", "Q6 sender sent a message", nil}, []any{push["title"], push["body"], push["purpose"]})
	require.Equal(t, "a group chat", eventPush(otherGroup)["title"], "a generated group name is no name")
	// A push digest window the previous version opened delivers nothing, though the recipient chose push for direct chats.
	_, err = pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
		SELECT a.entity_id,a.actor_id,a.attribute_type_id,'user_conversation_message_direct/push',a.value FROM entity_actor_attribute a
		JOIN attribute_type t ON t.id=a.attribute_type_id WHERE t.name='notification_debounce' AND a.actor_id=$1`, recipient)
	require.NoError(t, err)
	var tracks int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
		WHERE t.name='notification_debounce' AND a.actor_id=$1`, recipient).Scan(&tracks))
	require.Equal(t, 2, tracks, "the opted-in email track and the old push window")
	fire := func() {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE entity_actor_attribute a SET value=jsonb_set(a.value,'{quiet_until}',to_jsonb(now() - interval '1 second'))
			FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.name='notification_debounce' AND a.actor_id=$1`, recipient)
		require.NoError(t, err)
	}
	fire()
	for range tracks {
		worked, err := store.MaterializeDueNotification(ctx, origin)
		require.NoError(t, err)
		require.True(t, worked)
	}
	var digests int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE recipient_id=$1 AND purpose LIKE 'user_conversation_message_%'
		AND channel='push'`, recipient).Scan(&digests))
	require.Zero(t, digests, "a chat has no push digest")

	var digestEmail []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM notification_delivery WHERE recipient_id=$1
		AND purpose='user_conversation_message_direct' AND channel='email'`, recipient).Scan(&digestEmail))
	var message []byte
	require.NoError(t, json.Unmarshal(digestEmail, &message))
	digest, err := mail.ReadMessage(bytes.NewReader(message))
	require.NoError(t, err)
	require.Equal(t, "Q6 sender sent you a message", digest.Header.Get("Subject"))
	require.Empty(t, digest.Header.Get("Reply-To"))
	html, err := io.ReadAll(quotedprintable.NewReader(digest.Body))
	require.NoError(t, err)
	require.Contains(t, string(html), origin+"/?chat="+direct.String())
	require.Contains(t, string(html), "https://welcome.alkem.io/email/alkemio-logo.png")
	require.Contains(t, string(html), "<!--[if mso]>")
	require.Contains(t, string(html), "<b>Q6 sender</b> — 1")
	require.NotContains(t, string(html), "synthetic text")

	read := stack.send(t, direct, "q6-direct-then-read", body, http.StatusOK)
	intake(direct)
	address := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(direct))
	stack.call(t, stack.core, http.MethodPost, address+"/receipt/m.read/"+url.PathEscape(read),
		"recipient", "application/json", []byte("{}"), http.StatusOK)
	fire()
	worked, err := store.MaterializeDueNotification(ctx, origin)
	require.NoError(t, err)
	require.True(t, worked)
	var copies int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE recipient_id=$1
		AND purpose='user_conversation_message_direct' AND channel='email'`, recipient).Scan(&copies))
	require.Equal(t, 1, copies, "a Matrix receipt before due prevents a second digest")

	groupDigest := `(SELECT id FROM attribute_type WHERE namespace='core' AND name='user_conversation_message_group')`
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push) SELECT $1,id,false,true,false FROM `+groupDigest+` p`, recipient)
	require.NoError(t, err)
	stack.send(t, group, "q6-group-then-muted", plain, http.StatusOK)
	intake(group)
	_, err = pool.Exec(ctx, `UPDATE notification_preference SET email=false WHERE user_id=$1 AND purpose_id=`+groupDigest, recipient)
	require.NoError(t, err)
	fire()
	worked, err = store.MaterializeDueNotification(ctx, origin)
	require.NoError(t, err)
	require.True(t, worked)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE recipient_id=$1
		AND purpose='user_conversation_message_group'`, recipient).Scan(&copies))
	require.Zero(t, copies, "turning the e-mail off after intake still prevents the pending digest")

	var space, updates uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Q6 updates',
		'{"parent_rights_policy":"inherit","visibility":"active"}'::jsonb,
		(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "q6-"+uuid.NewString(), sender).Scan(&space))
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')
			ON CONFLICT DO NOTHING`, recipient, space)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by) VALUES('room',$1,$2) RETURNING id`, space, sender).Scan(&updates); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO room(id,kind,state) VALUES($1,'updates','provisioned')`, updates)
		return err
	}))
	assertNoticePath := func(room, parent uuid.UUID, purpose, suffix string) {
		t.Helper()
		page, err := store.ReadSubtreePage(ctx, app.SubtreeQuery{IDs: []uuid.UUID{parent}, Selection: app.SpaceSelection{Fields: []string{"url"}, Parents: true}}, nil, nil, 1)
		require.NoError(t, err)
		headers := page.Headers
		path := ""
		if canonical := headers[parent].URL(headers); canonical != nil {
			path = *canonical
		}
		var actual string
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.payload->>'url' FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
 WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 AND d.channel='push' ORDER BY o.id DESC LIMIT 1`,
			room, purpose, recipient).Scan(&actual))
		require.Equal(t, path+suffix, actual)
	}
	event := stack.send(t, updates, "q6-update", body, http.StatusOK)
	intake(updates)
	assertNoticePath(updates, space, "space_communication_updates", "/updates")
	require.Contains(t, string(inbox(recipient)), `"type":"space_communication_updates"`)
	require.Contains(t, string(inbox(recipient)), `"type":"mention","messageText":"synthetic text","messageMediaKind":null`)
	require.Contains(t, string(inbox(stranger)), `"notifications":0`)
	var mention []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
		WHERE purpose='mention' AND recipient_id=$1 AND channel='email'`, recipient).Scan(&mention))
	require.NoError(t, json.Unmarshal(mention, &message))
	mentionMail, err := mail.ReadMessage(bytes.NewReader(message))
	require.NoError(t, err)
	require.Equal(t, "Q6 sender mentioned you in a comment on Alkemio", mentionMail.Header.Get("Subject"))
	require.Equal(t, "<q6-sender@example.test>", mentionMail.Header.Get("Reply-To"))

	stack.redact(t, updates, event, "q6-remove")
	intake(updates)
	require.Contains(t, string(inbox(recipient)), `"notifications":0`)
	late := stack.send(t, updates, "q6-late-sent", body, http.StatusOK)
	var lateSent int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND aggregate_id=$2
		AND payload->>'operation'='sent' ORDER BY id DESC LIMIT 1`, source, updates).Scan(&lateSent))
	stack.redact(t, updates, late, "q6-late-removed")
	intake(updates)
	suppressions := logs.FilterMessage("notification intake suppressed").All()
	require.Len(t, suppressions, 1)
	require.Equal(t, "source_removed", suppressions[0].ContextMap()["outcome"])
	require.Equal(t, lateSent, suppressions[0].ContextMap()["outboxID"])
	require.Contains(t, string(inbox(recipient)), `"notifications":0`)
	var suppressed int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
		WHERE recipient_id=$1 AND outcome='source_removed' AND payload IS NULL AND destination IS NULL`, recipient).Scan(&suppressed))
	require.Equal(t, 5, suppressed, "the update's four and the removed group message's unsent push")

	parent := convImportedText(t, pool, updates, recipient, time.Now().Add(-time.Hour).UnixMilli(), "synthetic parent")
	reply := []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"synthetic reply","m.relates_to":{"m.in_reply_to":{"event_id":%q}}}`, matrixclient.Event(parent)))
	stack.send(t, updates, "q6-reply", reply, http.StatusOK)
	intake(updates)
	require.Contains(t, string(inbox(recipient)), `"type":"comment_reply","messageText":"synthetic reply"`)

	comments := peekForumRoom(t, pool, sender)
	var post uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, comments).Scan(&post))
	stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/pushrules/global/override/"+url.PathEscape(stack.ids.Room(comments)),
		"recipient", "application/json", muteRuleBody(stack.ids.Room(comments)), http.StatusOK)
	stack.send(t, comments, "q6-post-mention", body, http.StatusOK)
	intake(comments)
	assertNoticePath(comments, post, "mention", "")
	require.Contains(t, string(inbox(recipient)), `"posts":["`+post.String()+`"]`)

	var article, articleComments uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
 VALUES(create_entity_with_profile('post',$1,'q6-article','Q6 article',p_created_by=>$2),'text','text') RETURNING id`,
			space, sender).Scan(&article); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Q6 article',p_created_by=>$2),'comments') RETURNING id`,
			article, sender).Scan(&articleComments)
	}))
	stack.send(t, articleComments, "q6-article-mention", body, http.StatusOK)
	intake(articleComments)
	assertNoticePath(articleComments, article, "mention", "")
	stack.send(t, articleComments, "q6-callout-comment", []byte(`{"msgtype":"m.text","body":"ordinary callout comment"}`), http.StatusOK)
	intake(articleComments)
	assertNoticePath(articleComments, article, "space_collaboration_callout_comment", "")
	require.Contains(t, string(inbox(recipient)), `"type":"space_collaboration_callout_comment"`)
	var contentPushes int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
		WHERE o.aggregate_id=ANY($1) AND d.purpose=$2`, []uuid.UUID{updates, comments, articleComments}, kind.ChatPusherPurpose).Scan(&contentPushes))
	require.Zero(t, contentPushes, "a content room's messages are no chat event pushes, though the recipient has a browser")

	creation := app.Creation{Repo: store}
	handle := "org-" + uuid.NewString()
	org, _, err := creation.CreateOrganization(ctx, entity.PlatformID, workerActor, &handle, app.CreationProfile{Name: "Mentioned organization"})
	require.NoError(t, err)
	require.NoError(t, creation.AssignRole(ctx, workerActor, recipient, org, "admin"))
	organizationMessage := []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"Organization mention","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(org)))
	event = stack.send(t, articleComments, "q6-organization-mention", organizationMessage, http.StatusOK)
	intake(articleComments)
	require.Contains(t, string(inbox(recipient)), `"type":"organization_mention"`)
	require.NoError(t, pool.QueryRow(ctx, `SELECT d.payload FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
		WHERE o.aggregate_id=$1 AND d.purpose='organization_mention' AND d.recipient_id=$2 AND d.channel='email'`,
		articleComments, recipient).Scan(&mention))
	require.NoError(t, json.Unmarshal(mention, &message))
	organizationMail, err := mail.ReadMessage(bytes.NewReader(message))
	require.NoError(t, err)
	require.Equal(t, "Q6 sender mentioned Mentioned organization in a comment on Alkemio", organizationMail.Header.Get("Subject"))
	stack.redact(t, articleComments, event, "q6-organization-remove")
	intake(articleComments)
	require.NotContains(t, string(inbox(recipient)), `"type":"organization_mention"`)

	verifyGroupChatMentions(t, ctx, pool, store, stack, graph, sender, stranger, org, func(actor uuid.UUID) {
		require.NoError(t, creation.AssignRole(ctx, workerActor, actor, org, "admin"))
	}, intake, inbox)

	verifyContentRoomNotifications(t, ctx, pool, store, stack, article, space, recipient, intake, inbox)

	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewGray(image.Rect(0, 0, 32, 32))))
	var captioned uuid.UUID
	for _, file := range []struct {
		name, mime, wireKind, mediaKind string
		body                            string
		filename, caption               *string
		data                            []byte
	}{
		{"notice.png", "image/png", "m.image", "IMAGE", "legacy.png", nil, nil, pngBytes.Bytes()},
		{"notice.pdf", "application/pdf", "m.file", "FILE", "notice.pdf", new("notice.pdf"), nil, []byte("%PDF-1.7\n")},
		{"caption.png", "image/png", "m.image", "IMAGE", "A caption", new("caption.png"), new("A caption"), pngBytes.Bytes()},
	} {
		raw := stack.call(t, stack.file, http.MethodPost, "/_matrix/media/v3/upload?filename="+file.name,
			"uploader", file.mime, file.data, http.StatusOK)
		uri := mediaStackField(t, raw, "content_uri")
		content := struct {
			MsgType  string              `json:"msgtype"`
			Body     string              `json:"body"`
			URL      string              `json:"url"`
			Filename *string             `json:"filename,omitempty"`
			Mentions map[string][]string `json:"m.mentions"`
		}{file.wireKind, file.body, uri, file.filename, map[string][]string{"user_ids": {stack.ids.User(recipient)}}}
		raw, err = json.Marshal(content)
		require.NoError(t, err)
		event := stack.send(t, group, file.name, raw, http.StatusOK)
		message, err := matrixclient.ParseEvent(event)
		require.NoError(t, err)
		intake(group)
		assertMediaNotice(t, inbox(recipient), message, file.mediaKind, file.caption)
		if file.caption != nil {
			captioned = message
			require.Equal(t, event, stack.send(t, group, file.name, raw, http.StatusOK))
			content.Filename = new("different.png")
			changed, err := json.Marshal(content)
			require.NoError(t, err)
			stack.send(t, group, file.name, changed, http.StatusBadRequest)
		}
	}
	// Historical replacements are read even though native Matrix edits are text-only.
	for _, edit := range []struct {
		body    string
		caption *string
	}{{"caption.png", nil}, {"Updated caption", new("Updated caption")}} {
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload,relation_id,relation_kind)
 SELECT $1,id,$2,(SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$1),
        jsonb_build_object('body',$3::text,'refs',jsonb_build_object('actors','[]'::jsonb,'subjects','[]'::jsonb)),$4,'replace'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='replace'`, group, sender, edit.body, captioned)
		require.NoError(t, err)
		assertMediaNotice(t, inbox(recipient), captioned, "IMAGE", edit.caption)
	}
}

func TestMatrixChatMuteOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	const source, origin = "chat.message.changed.v1", "https://platform.test"
	pool := testkit.RegistryDatabase(t)
	sender, senderSubject := convOtherActor(t, pool, "mute-sender", "Mute sender")
	recipient, recipientSubject := convOtherActor(t, pool, "mute-recipient", "Mute recipient")
	direct, group := convRoom(t, pool, sender, recipient, true), convRoom(t, pool, sender, recipient, false)
	otherGroup := convRoom(t, pool, sender, recipient, false)
	// A group of three, as a group of two matches the one-to-one rule (room_member_count 2, as Synapse counts members).
	third, _ := convOtherActor(t, pool, "mute-third", "Mute third")
	_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, third, otherGroup)
	require.NoError(t, err)
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader":  {Subject: senderSubject, RequesterID: sender, EffectiveID: sender, DeviceID: "MUTE-SEND"},
		"recipient": {Subject: recipientSubject, RequesterID: recipient, EffectiveID: recipient, DeviceID: "MUTE-READ"},
	})
	dbSource := pgscope.New(pool)
	store := postgres.NewStore(dbSource, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), dbSource, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	workerActor, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	broker := testBroker(t, runtimeStartupNATS(t))
	ctx, cancel := context.WithTimeout(app.WithActor(t.Context(), app.ActorContext{Requester: workerActor, Effective: workerActor}), 30*time.Second)
	defer cancel()
	worker := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: workerActor, Logger: zap.NewNop(), Origin: origin}
	consumer, err := broker.Consumer(ctx, "chat-mute-"+uuid.NewString(), []kind.Binding{{Kind: source}, {Kind: "chat.call.ringing.v1"},
		{Kind: app.NativeMessageTextChangedKind}, {Kind: kind.ChatReceiptSourceKind}}, worker, store,
		[]time.Duration{time.Second})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(ctx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	intake := func(room uuid.UUID) {
		t.Helper()
		_, err := store.PublishBatch(ctx, 100, broker.Publish)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var pending int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind IN ($1,$3,$4,$5) AND aggregate_id=$2
				AND NOT notification_intake_complete`, source, room, "chat.call.ringing.v1", app.NativeMessageTextChangedKind,
				kind.ChatReceiptSourceKind).Scan(&pending)
			return err == nil && pending == 0
		}, 5*time.Second, 20*time.Millisecond)
	}
	tag := func(room uuid.UUID, name, method string, body []byte) {
		t.Helper()
		stack.call(t, stack.core, method, "/_matrix/client/v3/user/"+url.PathEscape(stack.ids.User(recipient))+
			"/rooms/"+url.PathEscape(stack.ids.Room(room))+"/tags/"+name, "recipient", "application/json", body, http.StatusOK)
	}
	// mute sets or clears the recipient's mute of a room: the room override push rule stock clients write (#453).
	mute := func(room uuid.UUID, on bool) {
		t.Helper()
		path := "/_matrix/client/v3/pushrules/global/override/" + url.PathEscape(stack.ids.Room(room))
		if !on {
			stack.call(t, stack.core, http.MethodDelete, path, "recipient", "", nil, http.StatusOK)
			return
		}
		stack.call(t, stack.core, http.MethodPut, path, "recipient", "application/json", muteRuleBody(stack.ids.Room(room)), http.StatusOK)
	}
	settle := func(actor uuid.UUID) {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE entity_actor_attribute a SET value=jsonb_set(a.value,'{quiet_until}',to_jsonb(now() - interval '1 second'))
			FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.name='notification_debounce' AND a.actor_id=$1`, actor)
		require.NoError(t, err)
		worked := true
		for worked {
			worked, err = store.MaterializeDueNotification(ctx, origin)
			require.NoError(t, err)
		}
	}
	// The recipient and the sender have a browser each, which takes each chat event their rules notify them of as one push
	// (the user, 2027-01-02: '"My recommendation: follow everyone else" yes'); the stock pusher subtest removes them.
	browsers := []string{"mute-browser-recipient", "mute-browser-sender"}
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
		SELECT b.actor,t.id,b.endpoint,'active',now() FROM unnest($1::uuid[],$2::text[]) b(actor,endpoint)
		JOIN attribute_type t ON t.namespace='push' AND t.name='transport.webpush'`, []uuid.UUID{recipient, sender}, browsers)
	require.NoError(t, err)
	// pushes is how many pushes of the room's events the actor has, and labelled how many of them a mention labels.
	pushes := func(actor, room uuid.UUID) (n, labelled int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE d.payload->>'purpose'=$4)
			FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 AND d.channel='push'`,
			room, kind.ChatPusherPurpose, actor, kind.ChatMentionPurpose).Scan(&n, &labelled))
		return n, labelled
	}
	pushed := func(actor, room uuid.UUID) int {
		t.Helper()
		n, _ := pushes(actor, room)
		return n
	}
	directEmails := func() (n int) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE recipient_id=$1
			AND purpose='user_conversation_message_direct' AND channel='email'`, recipient).Scan(&n))
		return n
	}
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,false,true,true FROM attribute_type WHERE namespace='core' AND name='user_conversation_message_direct'`, recipient)
	require.NoError(t, err)
	plain := []byte(`{"msgtype":"m.text","body":"synthetic text"}`)

	stack.send(t, otherGroup, "mute-control", plain, http.StatusOK)
	intake(otherGroup)
	require.Equal(t, 1, pushed(recipient, otherGroup), "an unmuted group alerts")

	mute(group, true)
	stack.send(t, group, "mute-muted-only", plain, http.StatusOK)
	intake(group)
	require.Zero(t, pushed(recipient, group), "a message in a muted room pushes nothing")

	stack.send(t, otherGroup, "mute-both-unmuted", plain, http.StatusOK)
	stack.send(t, group, "mute-both-muted", plain, http.StatusOK)
	intake(otherGroup)
	intake(group)
	require.Equal(t, 2, pushed(recipient, otherGroup))
	require.Zero(t, pushed(recipient, group), "each event is judged in its own room")

	stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(group))+"/send/m.room.message/mute-own",
		"recipient", "application/json", plain, http.StatusOK)
	intake(group)
	require.Equal(t, 1, pushed(sender, group), "the recipient's mute does not silence the sender")

	emails := directEmails()
	stack.send(t, direct, "mute-direct-pending", plain, http.StatusOK)
	intake(direct)
	require.Equal(t, 1, pushed(recipient, direct), "a direct message pushes at once")
	mute(direct, true)
	stack.send(t, direct, "mute-direct-after", plain, http.StatusOK)
	intake(direct)
	settle(recipient)
	require.Equal(t, 1, pushed(recipient, direct), "a muted direct room pushes nothing")
	require.Equal(t, emails, directEmails(), "nor sends its email digest, one pending before the mute included")

	mute(direct, false)
	tag(direct, "m.favourite", http.MethodPut, []byte("{}"))
	stack.send(t, direct, "mute-direct-unmuted", plain, http.StatusOK)
	intake(direct)
	require.Equal(t, 2, pushed(recipient, direct), "unmuting a pinned room restores its alerts")

	t.Run("a_muted_group_silences_its_mentions", func(t *testing.T) {
		unmuted, _ := convOtherActor(t, pool, "mute-mentioned", "Mute mentioned")
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, unmuted, group)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
			SELECT $1,id,'mute-browser-mentioned','active',now() FROM attribute_type WHERE namespace='push' AND name='transport.webpush'`, unmuted)
		require.NoError(t, err)
		mute(group, true)
		stack.send(t, group, "mute-mention", []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"muted mention","m.mentions":{"user_ids":[%q,%q]}}`,
			stack.ids.User(recipient), stack.ids.User(unmuted))), http.StatusOK)
		intake(group)
		mentions := func(actor uuid.UUID) (sent, notices int) {
			t.Helper()
			require.NoError(t, pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
				 WHERE o.aggregate_id=$1 AND d.purpose='mention' AND d.recipient_id=$2),
				(SELECT count(*) FROM notification n JOIN attribute_type t ON t.id=n.type_id
				 WHERE n.recipient_id=$2 AND t.kind='notification' AND t.name='mention')`, group, actor).Scan(&sent, &notices))
			_, labelled := pushes(actor, group)
			return sent + labelled, notices
		}
		sent, notices := mentions(recipient)
		require.Zero(t, sent, "a muted group chat sends no mention")
		require.Zero(t, notices)
		sent, notices = mentions(unmuted)
		require.Equal(t, 1, sent, "an unmuted member mentioned in the same message gets the message's push, labelled as the mention")
		require.Equal(t, 1, notices)
	})

	// Element's per-room "Mentions and keywords only" (#375) alerts a message that mentions the reader and no other; a
	// ring alerts the other members at once (#265), through mentions-only but not through a mute.
	t.Run("mentions_only_alerts_mentions_and_rings", func(t *testing.T) {
		quiet := convRoom(t, pool, sender, recipient, false)
		rule := "/_matrix/client/v3/pushrules/global/room/" + url.PathEscape(stack.ids.Room(quiet))
		stack.call(t, stack.core, http.MethodPut, rule, "recipient", "application/json", []byte(`{"actions":[]}`), http.StatusOK)
		stack.send(t, quiet, "quiet-plain", plain, http.StatusOK)
		intake(quiet)
		require.Zero(t, pushed(recipient, quiet), "a plain message in a mentions-only room pushes nothing")
		stack.send(t, quiet, "quiet-mention", []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"quiet mention","m.mentions":{"user_ids":[%q]}}`,
			stack.ids.User(recipient))), http.StatusOK)
		intake(quiet)
		n, labelled := pushes(recipient, quiet)
		require.Equal(t, []int{1, 1}, []int{n, labelled}, "a mention in a mentions-only room alerts, labelled as the mention")
		rings := func(actor uuid.UUID) (n int) {
			t.Helper()
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
				WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.channel='push' AND d.recipient_id=$3`, quiet, kind.ChatCallPurpose, actor).Scan(&n))
			return n
		}
		// This stack mounts no call routes (no LiveKit); the Matrix route's ring fact is witnessed in testMountedMatrixCall.
		caller := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: sender, Effective: sender}),
			app.MessageIdentity{DeviceID: "MUTE-SEND", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
		ring := func(txn string) {
			t.Helper()
			_, err := store.WriteCallEvent(caller, app.CallEvent{Room: quiet, Type: "org.matrix.msc4075.rtc.notification",
				Content: json.RawMessage(`{"notification_type":"ring","m.call.intent":"video","m.mentions":{"room":true},"sender_ts":1767000000000,"lifetime":30000}`), Txn: txn,
				Mentions: &app.MessageMentions{Room: new(true)}}) // as the Matrix route decodes its m.mentions
			require.NoError(t, err)
			intake(quiet)
		}
		ring("quiet-ring-member")
		require.Zero(t, rings(recipient), "a member below the room's notification level rings no one with a room mention")
		_, err := pool.Exec(ctx, `UPDATE credential SET role='admin' WHERE actor_id=$1 AND resource_id=$2`, sender, quiet)
		require.NoError(t, err)
		ring("quiet-ring")
		require.Equal(t, 1, rings(recipient), "the room's admin rings it, through the mentions-only rule")
		var video bool
		var expires int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT (d.payload->>'video')::boolean,(d.payload->>'expires')::bigint FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3`, quiet, kind.ChatCallPurpose, recipient).Scan(&video, &expires))
		require.True(t, video, "a video call rings as one")
		require.Equal(t, int64(1767000030000), expires, "the ring's push expires at its sender_ts plus lifetime")
		require.Zero(t, rings(sender), "the caller is not rung")
		mute(quiet, true)
		ring("muted-ring")
		require.Equal(t, 1, rings(recipient), "a muted room does not ring")
		// Every push is sent (the user's decision of 2026-12-30, #450): no per-minute budget holds a ring or a notice back,
		// so 25 mentions to one recipient within a minute are all pushed, beside a ring.
		mute(quiet, false)
		ring("unmuted-ring")
		require.Equal(t, 2, rings(recipient), "an unmuted room rings again")
		for i := range 25 {
			stack.send(t, quiet, fmt.Sprintf("minute-mention-%d", i), []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"mention %d","m.mentions":{"user_ids":[%q]}}`,
				i, stack.ids.User(recipient))), http.StatusOK)
			intake(quiet)
		}
		_, labelled = pushes(recipient, quiet)
		require.Equal(t, 26, labelled, "25 pushes to one recipient in one minute are all sent")
		mute(quiet, true)
	})

	// A ring outside a direct or group room rings no one (#265).
	t.Run("a_ring_outside_a_chat_rings_no_one", func(t *testing.T) {
		forum := peekForumRoom(t, pool, sender)
		caller := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: sender, Effective: sender}),
			app.MessageIdentity{DeviceID: "MUTE-SEND", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
		_, err := store.WriteCallEvent(caller, app.CallEvent{Room: forum, Type: "org.matrix.msc4075.rtc.notification", Txn: "forum-ring",
			Content:  json.RawMessage(fmt.Sprintf(`{"notification_type":"ring","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(recipient))),
			Mentions: &app.MessageMentions{ActorIDs: []uuid.UUID{recipient}}})
		require.NoError(t, err, "a forum may carry a ring signal")
		intake(forum)
		var rung int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2`, forum, kind.ChatCallPurpose).Scan(&rung))
		require.Zero(t, rung)
	})

	// Keywords and the account toggles are standard push rules (#375, seed decision 2026-12-29): a keyword alerts through
	// a mentions-only room, a default rule turned off or changed to not notify stops its alerts, and the master rule stops
	// every alert.
	t.Run("keywords_and_account_toggles_change_alerts", func(t *testing.T) {
		rules := func(method, path, body string) {
			t.Helper()
			stack.call(t, stack.core, method, "/_matrix/client/v3/pushrules/global/"+path, "recipient", "application/json", []byte(body), http.StatusOK)
		}
		settled := func(room uuid.UUID, txn, body string) int {
			t.Helper()
			stack.send(t, room, txn, []byte(body), http.StatusOK)
			intake(room)
			return pushed(recipient, room)
		}
		keywordRoom := convRoom(t, pool, sender, recipient, false)
		rules(http.MethodPut, "room/"+url.PathEscape(stack.ids.Room(keywordRoom)), `{"actions":[]}`)
		rules(http.MethodPut, "content/launch", `{"pattern":"launch*","actions":["notify",{"set_tweak":"highlight"}]}`)
		require.Zero(t, settled(keywordRoom, "keyword-plain", string(plain)), "a plain message in a mentions-only room pushes nothing")
		require.Equal(t, 1, settled(keywordRoom, "keyword-hit", `{"msgtype":"m.text","body":"Launching today"}`),
			"a keyword alerts through the mentions-only rule")
		_, labelled := pushes(recipient, keywordRoom)
		require.Zero(t, labelled, "a keyword alone is no mention")
		rules(http.MethodDelete, "content/launch", "")
		require.Equal(t, 1, settled(keywordRoom, "keyword-removed", `{"msgtype":"m.text","body":"Launching again"}`), "a removed keyword alerts no more")

		rules(http.MethodPut, "underride/.m.rule.message/enabled", `{"enabled":false}`)
		before := pushed(recipient, otherGroup)
		require.Equal(t, before, settled(otherGroup, "toggle-off", string(plain)), "with the message rule off a group message alerts no one")
		pair := convRoom(t, pool, sender, recipient, false)
		require.Equal(t, 1, settled(pair, "toggle-pair", string(plain)), "a group of two matches the one-to-one rule, which still alerts")
		rules(http.MethodPut, "underride/.m.rule.message/enabled", `{"enabled":true}`)
		require.Equal(t, before+1, settled(otherGroup, "toggle-on", string(plain)), "turning it on again restores the alerts")
		directBefore := pushed(recipient, direct)
		rules(http.MethodPut, "underride/.m.rule.room_one_to_one/actions", `{"actions":[]}`)
		require.Equal(t, directBefore, settled(direct, "toggle-direct", string(plain)), "a one-to-one rule that does not notify silences direct messages")
		rules(http.MethodPut, "underride/.m.rule.room_one_to_one/actions", `{"actions":["notify",{"set_tweak":"sound","value":"default"}]}`)
		// A group-chat mention follows the same rules: with the mention and message rules off, only a group of two's
		// one-to-one rule notifies.
		rules(http.MethodPut, "underride/.m.rule.message/enabled", `{"enabled":false}`)
		rules(http.MethodPut, "override/.m.rule.is_user_mention/enabled", `{"enabled":false}`)
		silentMention := func(room uuid.UUID, txn string) (n, labelled int) {
			t.Helper()
			before := pushed(recipient, room)
			stack.send(t, room, txn, []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"silent mention","m.mentions":{"user_ids":[%q]}}`,
				stack.ids.User(recipient))), http.StatusOK)
			intake(room)
			n, labelled = pushes(recipient, room)
			return n - before, labelled
		}
		n, _ := silentMention(otherGroup, "toggle-mention-three")
		require.Zero(t, n, "a group of three's mention notifies no one with those rules off")
		n, labelled = silentMention(pair, "toggle-mention-pair")
		require.Equal(t, []int{1, 1}, []int{n, labelled}, "a group of two's mention notifies through the one-to-one rule and is labelled a mention all the same (DESIGN-v3 D)")
		rules(http.MethodPut, "override/.m.rule.is_user_mention/enabled", `{"enabled":true}`)
		rules(http.MethodPut, "underride/.m.rule.message/enabled", `{"enabled":true}`)

		master := convRoom(t, pool, sender, recipient, false)
		rules(http.MethodPut, "override/.m.rule.master/enabled", `{"enabled":true}`)
		stack.send(t, master, "master-mention", []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"master mention","m.mentions":{"user_ids":[%q]}}`,
			stack.ids.User(recipient))), http.StatusOK)
		intake(master)
		var mentioned int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose IN ('mention',$3) AND d.recipient_id=$2`, master, recipient, kind.ChatPusherPurpose).Scan(&mentioned))
		require.Zero(t, mentioned, "the master rule silences even a mention")
		rules(http.MethodPut, "override/.m.rule.master/enabled", `{"enabled":false}`)
	})

	// A reader with the Alkemio app, a browser and a stock pusher gets each chat event as one delivery, sent once to each
	// registration, and a mention labels that push instead of adding one (the user, 2027-01-02: '"My recommendation:
	// follow everyone else" yes').
	t.Run("one_push_per_event_reaches_each_registration_once", func(t *testing.T) {
		reader, _ := convOtherActor(t, pool, "mute-every-class", "Every class")
		room := convRoom(t, pool, sender, reader, false)
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, third, room)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,keys,app,status,last_active_at)
			SELECT $1,t.id,r.endpoint,r.keys::jsonb,r.app,'active',now() FROM (VALUES ('transport.apns','every-app',NULL,NULL),
			 ('transport.webpush','every-browser','{"auth":"a","p256dh":"k"}',NULL),
			 ('transport.matrix','every-pusher','{"pushkey":"EVERY","data":{"format":"event_id_only"}}','io.element.fixture')) r(name,endpoint,keys,app)
			JOIN attribute_type t ON t.namespace='push' AND t.name=r.name`, reader)
		require.NoError(t, err)
		var mu sync.Mutex
		calls := map[string]int{}
		record := func(endpoint string) {
			mu.Lock()
			defer mu.Unlock()
			calls[endpoint]++
		}
		native := func(_ context.Context, endpoint, _ string, _ json.RawMessage, _ app.PushMessage) error {
			record(endpoint)
			return nil
		}
		transports := notificationTransports{store: store, blocksEmail: emptyTestEmailBlacklist, senders: testSenders(map[string]any{
			"apns": native, "matrix": native, "webpush": func(_ context.Context, endpoint, _ string, _, _ json.RawMessage) error {
				record(endpoint)
				return nil
			}})}
		stack.send(t, room, "every-plain", plain, http.StatusOK)
		stack.send(t, room, "every-mention", []byte(fmt.Sprintf(`{"msgtype":"m.text","body":"every mention","m.mentions":{"user_ids":[%q]}}`,
			stack.ids.User(reader))), http.StatusOK)
		intake(room)
		rows, err := pool.Query(ctx, `SELECT d.outbox_id,d.destination_key,d.payload FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.recipient_id=$2 AND d.channel='push' AND d.purpose=$3`, room, reader, kind.ChatPusherPurpose)
		require.NoError(t, err)
		deliveries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.NotificationDelivery, error) {
			delivery := app.NotificationDelivery{Recipient: &reader, Purpose: kind.ChatPusherPurpose, Channel: "push"}
			return delivery, row.Scan(&delivery.OutboxID, &delivery.DestinationKey, &delivery.Payload)
		})
		require.NoError(t, err)
		require.Len(t, deliveries, 2, "one delivery per event")
		n, labelled := pushes(reader, room)
		require.Equal(t, []int{2, 1}, []int{n, labelled}, "the mention labels its event's push")
		var mentions int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.recipient_id=$2 AND d.purpose='mention' AND d.channel='push'`, room, reader).Scan(&mentions))
		require.Zero(t, mentions, "and is no push of its own")
		for _, delivery := range deliveries {
			require.NoError(t, transports.send(ctx, delivery))
			var slots int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d, jsonb_object_keys(d.destination)
				WHERE d.outbox_id=$1 AND d.purpose=$2 AND d.destination_key=$3 AND d.channel='push'`,
				delivery.OutboxID, kind.ChatPusherPurpose, delivery.DestinationKey).Scan(&slots))
			require.Equal(t, 3, slots, "one endpoint slot per registration")
		}
		require.Equal(t, map[string]int{"every-app": 2, "every-browser": 2, "every-pusher": 2}, calls, "each event reaches each registration once")
		// A read receipt's counts-only push, as the receipt source renders it, reaches the pusher alone.
		counts := app.NotificationDelivery{Recipient: &reader, DestinationKey: reader.String(), Purpose: kind.ChatPusherPurpose, Channel: "push",
			Payload: json.RawMessage(`{"title":"","body":"","url":""}`)}
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES('fixture.notification.v1',$1,'{}') RETURNING id`,
			reader).Scan(&counts.OutboxID))
		_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
			VALUES($1,$2,$3,'actor','push',$4)`, counts.OutboxID, counts.Purpose, reader, counts.Payload)
		require.NoError(t, err)
		clear(calls)
		require.NoError(t, transports.send(ctx, counts))
		require.Equal(t, map[string]int{"every-pusher": 1}, calls, "a receipt's counts reach the pusher alone")
	})

	// A stock Matrix client's pusher (#375, seed decision 2026-12-29): POST /pushers/set registers it on the caller's device,
	// GET /pushers lists it, and each event the owner's rules notify of goes to its push gateway as event_id_only.
	t.Run("a_stock_pusher_gets_each_notifying_event", func(t *testing.T) {
		// From here the recipient's one registration is the pusher they set, and the sender has none.
		_, err := pool.Exec(ctx, `DELETE FROM push_subscription WHERE endpoint=ANY($1)`, browsers)
		require.NoError(t, err)
		type gatewayNotification struct {
			EventID string           `json:"event_id"`
			RoomID  string           `json:"room_id"`
			Prio    string           `json:"prio"`
			Counts  map[string]any   `json:"counts"`
			Devices []map[string]any `json:"devices"`
		}
		received := make(chan gatewayNotification, 4)
		var rejecting atomic.Bool
		gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Notification gatewayNotification }
			if r.URL.Path != app.MatrixPushGatewayPath || json.NewDecoder(r.Body).Decode(&body) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			received <- body.Notification
			reply := `{"rejected":[]}`
			if rejecting.Load() {
				reply = `{"rejected":["PUSHKEY-A"]}`
			}
			_, _ = io.WriteString(w, reply)
		}))
		defer gateway.Close()
		pusher := map[string]any{"kind": "http", "app_id": "io.element.fixture", "pushkey": "PUSHKEY-A", "app_display_name": "Element",
			"device_display_name": "Phone", "lang": "en", "data": map[string]any{"url": gateway.URL + app.MatrixPushGatewayPath, "format": "event_id_only"}}
		with := func(change func(map[string]any, map[string]any)) map[string]any {
			changed := maps.Clone(pusher)
			data := maps.Clone(pusher["data"].(map[string]any))
			changed["data"] = data
			change(changed, data)
			return changed
		}
		set := func(token string, body map[string]any, status int, code string) {
			t.Helper()
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			reply := stack.call(t, stack.core, http.MethodPost, "/_matrix/client/v3/pushers/set", token, "application/json", raw, status)
			require.Contains(t, string(reply), code)
		}
		for name, change := range map[string]func(p, data map[string]any){
			"M_MISSING_PARAM": func(p, _ map[string]any) { delete(p, "kind") },
			"M_INVALID_PARAM": func(p, _ map[string]any) { p["kind"] = "email" },
		} {
			set("recipient", with(change), http.StatusBadRequest, name)
		}
		for _, change := range []func(p, data map[string]any){
			func(_, data map[string]any) { data["url"] = "http://gateway.test" + app.MatrixPushGatewayPath },
			func(_, data map[string]any) { data["url"] = gateway.URL + "/notify" },
			func(_, data map[string]any) { delete(data, "format") },
			func(p, _ map[string]any) { p["app_id"] = strings.Repeat("a", 65) },
			func(p, _ map[string]any) { p["pushkey"] = strings.Repeat("k", 513) },
			func(p, _ map[string]any) { delete(p, "lang") },
		} {
			set("recipient", with(change), http.StatusBadRequest, "M_INVALID_PARAM")
		}
		list := func(token string) string {
			t.Helper()
			return string(stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/pushers", token, "", nil, http.StatusOK))
		}
		require.JSONEq(t, `{"pushers":[]}`, list("recipient"), "a refused pusher stores nothing")
		set("recipient", pusher, http.StatusOK, "{}")
		wire, err := json.Marshal(map[string]any{"pushers": []any{pusher}})
		require.NoError(t, err)
		require.JSONEq(t, string(wire), list("recipient"))
		require.JSONEq(t, `{"pushers":[]}`, list("uploader"))
		var device string
		require.NoError(t, pool.QueryRow(ctx, `SELECT device_id FROM push_subscription WHERE user_id=$1 AND app='io.element.fixture'`, recipient).Scan(&device))
		require.Equal(t, "MUTE-READ", device, "the pusher is bound to the device that set it, so that device's logout ends it")

		latestOf := func(purpose string, room, actor uuid.UUID) (app.NotificationDelivery, int) {
			t.Helper()
			row := app.NotificationDelivery{Recipient: &actor, Purpose: purpose, Channel: "push"}
			var n int
			err := pool.QueryRow(ctx, `SELECT count(*) OVER (),d.outbox_id,d.destination_key,d.payload FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
				WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 ORDER BY d.outbox_id DESC LIMIT 1`,
				room, purpose, actor).Scan(&n, &row.OutboxID, &row.DestinationKey, &row.Payload)
			if errors.Is(err, pgx.ErrNoRows) {
				return row, 0
			}
			require.NoError(t, err)
			return row, n
		}
		latest := func(room, actor uuid.UUID) (app.NotificationDelivery, int) {
			return latestOf(kind.ChatPusherPurpose, room, actor)
		}
		transports := notificationTransports{store: store, blocksEmail: emptyTestEmailBlacklist, senders: testSenders(map[string]any{
			"matrix": push.MatrixGateway{Client: gateway.Client(), Matrix: stack.ids}.Send})}
		// unreadRooms is how many of the recipient's direct and group rooms their Matrix sync shows with notifications.
		unreadRooms := func() float64 {
			t.Helper()
			var sync struct {
				Rooms struct {
					Join map[string]struct {
						Unread app.ConversationUnread `json:"unread_notifications"`
					}
				}
			}
			require.NoError(t, json.Unmarshal(stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/sync", "recipient", "", nil, http.StatusOK), &sync))
			rows, err := pool.Query(ctx, `SELECT r.id FROM room r JOIN credential c ON c.resource_id=r.id WHERE c.actor_id=$1 AND r.kind IN ('direct','group')`, recipient)
			require.NoError(t, err)
			conversations, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			require.NoError(t, err)
			var n float64
			for _, room := range conversations {
				if sync.Rooms.Join[stack.ids.Room(room)].Unread.Notifications > 0 {
					n++
				}
			}
			return n
		}
		caller := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: sender, Effective: sender}),
			app.MessageIdentity{DeviceID: "PUSHER-RING", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
		_, earlier := latest(direct, recipient)
		ringID, err := store.WriteCallEvent(caller, app.CallEvent{Room: direct, Type: "org.matrix.msc4075.rtc.notification", Txn: "pusher-ring",
			Content:  json.RawMessage(fmt.Sprintf(`{"notification_type":"ring","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(recipient))),
			Mentions: &app.MessageMentions{ActorIDs: []uuid.UUID{recipient}}})
		require.NoError(t, err)
		intake(direct)
		// One ring decision rings the pusher and the call-capable apps alike, as a ring and never as a chat event.
		ringRow, ringRows := latestOf(kind.ChatCallPurpose, direct, recipient)
		require.Equal(t, 1, ringRows)
		_, n := latest(direct, recipient)
		require.Equal(t, earlier, n, "the ring is no chat event push")
		require.NoError(t, transports.send(ctx, ringRow))
		got := <-received
		require.Equal(t, []string{matrixclient.Event(ringID), "high"}, []string{got.EventID, got.Prio}, "the ring reaches the pusher's gateway, at high priority")
		directEvent := stack.send(t, direct, "pusher-direct", plain, http.StatusOK)
		intake(direct)
		row, n := latest(direct, recipient)
		require.Equal(t, earlier+1, n, "the message reaches the pusher")
		require.NoError(t, transports.send(ctx, row))
		got = <-received
		require.Equal(t, directEvent, got.EventID)
		require.Equal(t, stack.ids.Room(direct), got.RoomID)
		require.Equal(t, "high", got.Prio, "a direct message sounds, so it goes at high priority")
		require.Equal(t, map[string]any{"unread": unreadRooms(), "missed_calls": float64(1)}, got.Counts,
			"the counts are the owner's rooms with notifications, as their sync shows them, and the unread ring")
		require.Equal(t, []map[string]any{{"app_id": "io.element.fixture", "pushkey": "PUSHKEY-A", "data": map[string]any{"format": "event_id_only"}}},
			got.Devices, "the device's data goes without its url")
		require.ErrorIs(t, transports.send(ctx, app.NotificationDelivery{OutboxID: row.OutboxID, Recipient: &recipient, Channel: "push",
			Purpose: "user_conversation_message_direct", Payload: json.RawMessage(`{"title":"t","body":"b","url":"/"}`)}), app.ErrNotificationEndpointGone)
		require.Empty(t, received, "a pusher takes chat events, rings and counts only")
		// A ring that has ended reaches no gateway: its pusher push carries the ring's end, and no call sends it after.
		_, err = store.WriteCallEvent(caller, app.CallEvent{Room: direct, Type: "org.matrix.msc4075.rtc.notification", Txn: "pusher-ended-ring",
			Content: json.RawMessage(fmt.Sprintf(`{"notification_type":"ring","sender_ts":1767000000000,"lifetime":30000,"m.mentions":{"user_ids":[%q]}}`,
				stack.ids.User(recipient))), Mentions: &app.MessageMentions{ActorIDs: []uuid.UUID{recipient}}})
		require.NoError(t, err)
		intake(direct)
		ended, _ := latestOf(kind.ChatCallPurpose, direct, recipient)
		require.ErrorIs(t, transports.send(ctx, ended), app.ErrNotificationRingEnded)
		require.Empty(t, received, "an ended ring is not sent to the pusher's gateway")
		stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/rooms/"+url.PathEscape(stack.ids.Room(direct))+"/send/m.room.message/pusher-reply",
			"recipient", "application/json", plain, http.StatusOK)
		intake(direct)
		_, n = latest(direct, sender)
		require.Zero(t, n, "a member with no registration gets no chat push")

		groupEvent := stack.send(t, otherGroup, "pusher-group", plain, http.StatusOK)
		intake(otherGroup)
		row, _ = latest(otherGroup, recipient)
		require.NoError(t, transports.send(ctx, row))
		got = <-received
		require.Equal(t, groupEvent, got.EventID)
		require.Equal(t, "low", got.Prio, "a group message only notifies, so it goes at low priority")
		pair := convRoom(t, pool, sender, recipient, false)
		stack.send(t, pair, "pusher-pair", plain, http.StatusOK)
		intake(pair)
		row, _ = latest(pair, recipient)
		require.NoError(t, transports.send(ctx, row))
		require.Equal(t, "high", (<-received).Prio, "a group of two matches the one-to-one rule, so its message sounds")
		// The intake evaluates every default rule as the counts do: the recipient's display name highlights, a room
		// mention highlights only from a sender at the room's notification level, and an edit newly mentioning the
		// recipient pushes the edit event.
		pushedAs := func(txn string, content string) (string, string) {
			t.Helper()
			event := stack.send(t, otherGroup, txn, []byte(content), http.StatusOK)
			intake(otherGroup)
			row, _ := latest(otherGroup, recipient)
			require.NoError(t, transports.send(ctx, row))
			got := <-received
			require.Equal(t, event, got.EventID, "the gateway fetches the event sent")
			return got.EventID, got.Prio
		}
		var recipientName string
		require.NoError(t, pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, recipient).Scan(&recipientName))
		event, prio := pushedAs("pusher-named", fmt.Sprintf(`{"msgtype":"m.text","body":"hello %s"}`, recipientName))
		require.Equal(t, "high", prio, "the recipient's display name highlights")
		_, prio = pushedAs("pusher-room-member", `{"msgtype":"m.text","body":"all","m.mentions":{"room":true}}`)
		require.Equal(t, "low", prio, "a member's room mention only notifies")
		_, err = pool.Exec(ctx, `UPDATE credential SET role='admin' WHERE actor_id=$1 AND resource_id=$2`, sender, otherGroup)
		require.NoError(t, err)
		_, prio = pushedAs("pusher-room-admin", `{"msgtype":"m.text","body":"all","m.mentions":{"room":true}}`)
		require.Equal(t, "high", prio, "the admin's room mention highlights")
		edit, prio := pushedAs("pusher-edit", fmt.Sprintf(`{"msgtype":"m.text","body":"* edited","m.mentions":{"user_ids":[%[1]q]},
			"m.new_content":{"msgtype":"m.text","body":"edited","m.mentions":{"user_ids":[%[1]q]}},"m.relates_to":{"rel_type":"m.replace","event_id":%[2]q}}`,
			stack.ids.User(recipient), event))
		require.NotEqual(t, event, edit)
		require.Equal(t, "high", prio, "an edit newly mentioning the recipient pushes the edit event, highlighted")
		// One matcher decides a keyword for the push and the count alike (seed 2026-12-29): "foo" inside "éfoo" has no word
		// boundary before it, so neither highlights.
		rules := "/_matrix/client/v3/pushrules/global/"
		put := func(path, body string) {
			t.Helper()
			stack.call(t, stack.core, http.MethodPut, rules+path, "recipient", "application/json", []byte(body), http.StatusOK)
		}
		unreadIn := func(room uuid.UUID) app.ConversationUnread {
			t.Helper()
			var sync struct {
				Rooms struct {
					Join map[string]struct {
						Unread app.ConversationUnread `json:"unread_notifications"`
					}
				}
			}
			require.NoError(t, json.Unmarshal(stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/sync", "recipient", "", nil, http.StatusOK), &sync))
			return sync.Rooms.Join[stack.ids.Room(room)].Unread
		}
		groupUnread := func() app.ConversationUnread { return unreadIn(otherGroup) }
		put("content/foo", `{"pattern":"foo","actions":["notify",{"set_tweak":"highlight"}]}`)
		counted := groupUnread()
		_, prio = pushedAs("pusher-keyword-inside", `{"msgtype":"m.text","body":"éfoo"}`)
		require.Equal(t, "low", prio, "a keyword inside a word does not highlight the push")
		require.Equal(t, app.ConversationUnread{Notifications: counted.Notifications + 1, Highlights: counted.Highlights}, groupUnread(), "nor the count")
		_, prio = pushedAs("pusher-keyword", `{"msgtype":"m.text","body":"a foo"}`)
		require.Equal(t, "high", prio, "the keyword highlights the push")
		require.Equal(t, app.ConversationUnread{Notifications: counted.Notifications + 2, Highlights: counted.Highlights + 1}, groupUnread(), "and the count")
		// A display name is matched literally, punctuation and all, by the push and the count alike.
		_, err = pool.Exec(ctx, `UPDATE profile SET display_name='Dr. Who (ok)?' WHERE entity_id=$1`, recipient)
		require.NoError(t, err)
		counted = groupUnread()
		_, prio = pushedAs("pusher-name-pattern", `{"msgtype":"m.text","body":"hello DrX Who (ok)!"}`)
		require.Equal(t, "low", prio, "the name's dot is no wildcard")
		_, prio = pushedAs("pusher-name-literal", `{"msgtype":"m.text","body":"hello Dr. Who (ok)?"}`)
		require.Equal(t, "high", prio, "the name with its punctuation highlights")
		require.Equal(t, app.ConversationUnread{Notifications: counted.Notifications + 2, Highlights: counted.Highlights + 1}, groupUnread(), "and the count")
		_, err = pool.Exec(ctx, `UPDATE profile SET display_name=$2 WHERE entity_id=$1`, recipient, recipientName)
		require.NoError(t, err)
		// A keyword of wildcards alone matches an empty body, which is present, in the push and the count alike.
		put("content/anything", `{"pattern":"*","actions":["notify",{"set_tweak":"highlight"}]}`)
		counted = groupUnread()
		_, prio = pushedAs("pusher-empty-body", `{"msgtype":"m.text","body":""}`)
		require.Equal(t, "high", prio, "a wildcard keyword highlights an empty body")
		require.Equal(t, app.ConversationUnread{Notifications: counted.Notifications + 1, Highlights: counted.Highlights + 1}, groupUnread(), "and the count")
		stack.call(t, stack.core, http.MethodDelete, rules+"content/anything", "recipient", "", nil, http.StatusOK)
		// An edit is judged by its own text, though a later edit lands before the intake reads it.
		put("override/.m.rule.suppress_edits/enabled", `{"enabled":false}`)
		edited := stack.send(t, otherGroup, "pusher-edited", plain, http.StatusOK)
		replace := func(txn, body string) string {
			t.Helper()
			return stack.send(t, otherGroup, txn, fmt.Appendf(nil, `{"msgtype":"m.text","body":"* %[1]s","m.new_content":{"msgtype":"m.text",
				"body":%[1]q},"m.relates_to":{"rel_type":"m.replace","event_id":%[2]q}}`, body, edited), http.StatusOK)
		}
		keyworded := replace("pusher-edit-foo", "a foo")
		replace("pusher-edit-plain", "nothing here")
		intake(otherGroup)
		row = app.NotificationDelivery{Recipient: &recipient, DestinationKey: recipient.String(), Purpose: kind.ChatPusherPurpose, Channel: "push"}
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.outbox_id,d.payload FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 AND '$'||(d.payload->>'event')=$4`,
			otherGroup, kind.ChatPusherPurpose, recipient, keyworded).Scan(&row.OutboxID, &row.Payload))
		require.NoError(t, transports.send(ctx, row))
		got = <-received
		require.Equal(t, keyworded, got.EventID)
		require.Equal(t, "high", got.Prio, "the first edit's keyword highlights its push")
		// An edit that is a notice is judged as one, whatever the message it changes, by the push and the count alike.
		counted = groupUnread()
		_, noticed := latest(otherGroup, recipient)
		stack.send(t, otherGroup, "pusher-notice-edit", fmt.Appendf(nil, `{"msgtype":"m.notice","body":"* a foo","m.new_content":{
			"msgtype":"m.notice","body":"a foo"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, edited), http.StatusOK)
		intake(otherGroup)
		_, n = latest(otherGroup, recipient)
		require.Equal(t, noticed, n, "suppress_notices keeps the notice edit from the pusher")
		require.Equal(t, counted, groupUnread(), "and from the count")
		// The message itself is judged by its own text, though an edit adding the keyword lands before the intake reads it.
		original := stack.send(t, otherGroup, "pusher-original", plain, http.StatusOK)
		stack.send(t, otherGroup, "pusher-original-foo", fmt.Appendf(nil, `{"msgtype":"m.text","body":"* a foo","m.new_content":{
			"msgtype":"m.text","body":"a foo"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, original), http.StatusOK)
		intake(otherGroup)
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.outbox_id,d.payload FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 AND '$'||(d.payload->>'event')=$4`,
			otherGroup, kind.ChatPusherPurpose, recipient, original).Scan(&row.OutboxID, &row.Payload))
		require.NoError(t, transports.send(ctx, row))
		got = <-received
		require.Equal(t, original, got.EventID)
		require.Equal(t, "low", got.Prio, "a later edit's keyword does not highlight the message's own push")
		// A redacted edit supplies nothing, though the redaction lands before the intake reads the edit, and removing it
		// is no new event for the message it edited.
		pushesOf := func(event string) (pushes int) {
			t.Helper()
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
				WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 AND '$'||(d.payload->>'event')=$4`,
				otherGroup, kind.ChatPusherPurpose, recipient, event).Scan(&pushes))
			return pushes
		}
		editedPushes := pushesOf(edited)
		redacted := replace("pusher-edit-redacted", "another foo")
		stack.redact(t, otherGroup, redacted, "pusher-redact-edit")
		intake(otherGroup)
		require.Zero(t, pushesOf(redacted), "a redacted edit pushes nothing")
		require.Equal(t, editedPushes, pushesOf(edited), "nor does its removal push the edited message again")
		put("override/.m.rule.suppress_edits/enabled", `{"enabled":true}`)
		stack.call(t, stack.core, http.MethodDelete, rules+"content/foo", "recipient", "", nil, http.StatusOK)
		// Element X's per-room "All messages" under a silent account default notifies again (seed 2026-12-29, #450).
		put("underride/.m.rule.message/enabled", `{"enabled":false}`)
		// Sync counts a group of two under the one-to-one rule too, which still notifies without the message rule.
		quietGroup, quietPair := unreadIn(otherGroup), unreadIn(pair)
		stack.send(t, otherGroup, "count-silenced-group", plain, http.StatusOK)
		stack.send(t, pair, "count-silenced-pair", plain, http.StatusOK)
		require.Equal(t, quietGroup, unreadIn(otherGroup), "without the message rule a group of three counts nothing")
		require.Equal(t, quietPair.Notifications+1, unreadIn(pair).Notifications, "a group of two counts under the one-to-one rule")
		_, silenced := latest(otherGroup, recipient)
		stack.send(t, otherGroup, "pusher-silenced", plain, http.StatusOK)
		intake(otherGroup)
		_, still := latest(otherGroup, recipient)
		require.Equal(t, silenced, still, "without the message rule a group message pushes nothing")
		roomRule := rules + "room/" + url.PathEscape(stack.ids.Room(otherGroup))
		put(strings.TrimPrefix(roomRule, rules), `{"actions":["notify",{"set_tweak":"sound","value":"default"}]}`)
		_, prio = pushedAs("pusher-all-messages", string(plain))
		require.Equal(t, "high", prio, "an all-messages room rule pushes every message, with its sound")
		_, earlierPushes := latest(otherGroup, recipient)
		pushedAs("pusher-all-mention", fmt.Sprintf(`{"msgtype":"m.text","body":"all mention","m.mentions":{"user_ids":[%q]}}`, stack.ids.User(recipient)))
		labelledRow, n := latest(otherGroup, recipient)
		require.Equal(t, earlierPushes+1, n, "a mention in an all-messages room is one push")
		var label struct{ Purpose string }
		require.NoError(t, json.Unmarshal(labelledRow.Payload, &label))
		require.Equal(t, kind.ChatMentionPurpose, label.Purpose, "labelled as the mention")
		put(strings.TrimPrefix(roomRule, rules), `{"actions":["notify"]}`)
		_, prio = pushedAs("pusher-all-quiet", string(plain))
		require.Equal(t, "low", prio, "an all-messages room rule written without the sound only notifies (CodeRabbit on #450)")
		// It rings no one, though: a ring naming no one reaches no pusher and no call-capable app under "All messages".
		_, before := latest(otherGroup, recipient)
		_, err = store.WriteCallEvent(caller, app.CallEvent{Room: otherGroup, Type: "org.matrix.msc4075.rtc.notification", Txn: "pusher-unnamed-ring",
			Content: json.RawMessage(`{"notification_type":"ring"}`)})
		require.NoError(t, err)
		intake(otherGroup)
		_, n = latest(otherGroup, recipient)
		require.Equal(t, before, n, "a ring naming no one pushes nothing under an all-messages room rule")
		var rung int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3`, otherGroup, kind.ChatCallPurpose, recipient).Scan(&rung))
		require.Zero(t, rung, "nor does it ring the recipient's apps")
		stack.call(t, stack.core, http.MethodDelete, roomRule, "recipient", "", nil, http.StatusOK)
		put("underride/.m.rule.message/enabled", `{"enabled":true}`)
		_, before = latest(otherGroup, recipient)
		stack.send(t, otherGroup, "pusher-notice", []byte(`{"msgtype":"m.notice","body":"bot"}`), http.StatusOK)
		intake(otherGroup)
		_, n = latest(otherGroup, recipient)
		require.Equal(t, before, n, "suppress_notices keeps a notice from the pusher")
		_, before = latest(group, recipient)
		stack.send(t, group, "pusher-muted", plain, http.StatusOK)
		intake(group)
		_, n = latest(group, recipient)
		require.Equal(t, before, n, "a muted room pushes no event")

		// A read receipt that moves the recipient's position tells their pusher their counts alone, as a homeserver does
		// after a read (D1): no event, room or priority. The same receipt again moves nothing and tells nothing.
		read := stack.send(t, otherGroup, "pusher-read", plain, http.StatusOK)
		intake(otherGroup)
		receipt := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(otherGroup)) + "/receipt/m.read/" + url.PathEscape(read)
		stack.call(t, stack.core, http.MethodPost, receipt, "recipient", "application/json", []byte(`{}`), http.StatusOK)
		intake(otherGroup)
		countsOnly, told := latest(otherGroup, recipient)
		require.JSONEq(t, `{"title":"","body":"","url":""}`, string(countsOnly.Payload), "the receipt's push names no event")
		require.NoError(t, transports.send(ctx, countsOnly))
		got = <-received
		require.Empty(t, got.EventID+got.RoomID+got.Prio, "counts only")
		require.Contains(t, got.Counts, "unread")
		require.Len(t, got.Devices, 1)
		stack.call(t, stack.core, http.MethodPost, receipt, "recipient", "application/json", []byte(`{}`), http.StatusOK)
		intake(otherGroup)
		_, n = latest(otherGroup, recipient)
		require.Equal(t, told, n, "a receipt that moves nothing tells nothing")

		// A pusher bound to a device that is no longer live is no pusher: its owner gets no per-event push.
		setDevice := func(bound string) {
			t.Helper()
			_, err := pool.Exec(ctx, `UPDATE push_subscription SET device_id=$2 WHERE user_id=$1 AND app='io.element.fixture'`, recipient, bound)
			require.NoError(t, err)
		}
		setDevice("LOGGED-OUT")
		_, before = latest(otherGroup, recipient)
		stack.send(t, otherGroup, "pusher-dead-device", plain, http.StatusOK)
		intake(otherGroup)
		_, n = latest(otherGroup, recipient)
		require.Equal(t, before, n, "a pusher on a logged-out device takes no event")
		setDevice(device)

		rejecting.Store(true)
		stack.send(t, otherGroup, "pusher-rejected", plain, http.StatusOK)
		intake(otherGroup)
		row, _ = latest(otherGroup, recipient)
		require.ErrorIs(t, transports.send(ctx, row), app.ErrNotificationEndpointGone)
		<-received
		require.JSONEq(t, `{"pushers":[]}`, list("recipient"), "a pushkey the gateway rejects is deleted")

		set("recipient", pusher, http.StatusOK, "{}")
		set("uploader", with(func(p, _ map[string]any) { p["append"] = true }), http.StatusOK, "{}")
		require.Contains(t, list("recipient"), "PUSHKEY-A")
		require.Contains(t, list("uploader"), "PUSHKEY-A", "append keeps other people's pushers of the same pushkey")
		set("uploader", pusher, http.StatusOK, "{}")
		require.JSONEq(t, `{"pushers":[]}`, list("recipient"), "a pusher set without append ends other people's of the same pushkey")
		for range 2 {
			set("uploader", with(func(p, _ map[string]any) { p["kind"] = nil }), http.StatusOK, "{}")
		}
		require.JSONEq(t, `{"pushers":[]}`, list("uploader"), "kind null deletes the pusher")
	})
}

func assertMediaNotice(t *testing.T, data []byte, message uuid.UUID, mediaKind string, caption *string) {
	t.Helper()
	var reply struct {
		Data struct {
			Notifications struct {
				Edges []struct {
					Node struct {
						MessageText      *string
						MessageMediaKind string
						Payload          struct {
							Refs struct{ Messages []uuid.UUID }
						}
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(data, &reply))
	for _, edge := range reply.Data.Notifications.Edges {
		node := edge.Node
		if refs := node.Payload.Refs.Messages; len(refs) > 0 && refs[0] == message {
			require.Equal(t, mediaKind, node.MessageMediaKind)
			require.Equal(t, caption, node.MessageText)
			return
		}
	}
	t.Fatal("media notification missing")
}

func verifyGroupChatMentions(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *postgres.Store,
	stack matrixMediaStack, graph http.Handler, sender, stranger, org uuid.UUID, orgAdmin func(uuid.UUID),
	intake func(uuid.UUID), inbox func(uuid.UUID) []byte) {
	t.Helper()
	const purpose, origin = "user_conversation_message_group", "https://platform.test"
	mentioned, _ := convOtherActor(t, pool, "group-mentioned", "Mentioned")
	mixed, _ := convOtherActor(t, pool, "group-mixed", "Mixed preferences")
	other, _ := convOtherActor(t, pool, "group-other", "Unmentioned")
	quiet, _ := convOtherActor(t, pool, "group-quiet", "Group chat off")
	optedOut, _ := convOtherActor(t, pool, "group-opted-out", "Mentions off")
	orgAdmin(other)
	room := convRoom(t, pool, sender, mentioned, false)
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT member.id,$2,'member' FROM unnest($1::uuid[]) member(id)`,
		[]uuid.UUID{mixed, other, quiet, optedOut}, room)
	require.NoError(t, err)
	members := []uuid.UUID{mentioned, mixed, other, quiet, optedOut}
	preference := func(purpose string, inApp, email, push bool, actors ...uuid.UUID) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
			SELECT member.id,p.id,$3,$4,$5 FROM unnest($1::uuid[]) member(id)
			CROSS JOIN attribute_type p WHERE p.namespace='core' AND p.name=$2`, actors, purpose, inApp, email, push)
		require.NoError(t, err)
	}
	preference(purpose, false, true, true, mentioned, mixed, other, optedOut)
	preference(purpose, false, false, false, quiet)
	preference(kind.ChatMentionPurpose, true, false, true, mixed)
	preference(kind.ChatMentionPurpose, false, false, false, optedOut)
	// Three members have a browser, which takes the message's one push; a mention labels it (the user, 2027-01-02: '"My
	// recommendation: follow everyone else" yes'), and the group chat's old push choice governs it no more.
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
		SELECT member.id,t.id,'group-browser-'||member.id,'active',now() FROM unnest($1::uuid[]) member(id)
		JOIN attribute_type t ON t.namespace='push' AND t.name='transport.webpush'`, []uuid.UUID{mentioned, other, quiet})
	require.NoError(t, err)
	eventPush := func(actor uuid.UUID) string { return actor.String() + " " + kind.ChatPusherPurpose + " push" }

	outboxID := func(room uuid.UUID) int64 {
		var id int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT max(id) FROM outbox WHERE kind=$1 AND aggregate_id=$2`,
			kind.ChatNotificationSourceKind, room).Scan(&id))
		return id
	}
	deliveries := func(id int64) map[string]string {
		return textPairs(t, ctx, pool, `SELECT recipient_id::text||' '||purpose||' '||channel,COALESCE(payload->>'body','')
			FROM notification_delivery WHERE outbox_id=$1`, id)
	}
	fire := func(windows int) {
		_, err := pool.Exec(ctx, `UPDATE entity_actor_attribute a SET value=jsonb_set(a.value,'{quiet_until}',to_jsonb(now() - interval '1 second'))
			FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.name='notification_debounce' AND a.actor_id=ANY($1::uuid[])`, members)
		require.NoError(t, err)
		for range windows {
			due, err := store.MaterializeDueNotification(ctx, origin)
			require.NoError(t, err)
			require.True(t, due)
		}
		due, err := store.MaterializeDueNotification(ctx, origin)
		require.NoError(t, err)
		require.False(t, due, "each expected digest was already materialized")
	}
	chatName := func(id int64, actor uuid.UUID) *string {
		t.Helper()
		var name *string
		require.NoError(t, pool.QueryRow(ctx, `SELECT n.payload->>'chat_name' FROM notification n JOIN attribute_type t ON t.id=n.type_id
			WHERE n.outbox_id=$1 AND n.recipient_id=$2 AND t.name='mention'`, id, actor).Scan(&name))
		return name
	}
	// Element's shape: a plain body, an HTML pill per person and m.mentions naming them.
	elementMention := func(text string, actors ...uuid.UUID) []byte {
		t.Helper()
		users, pills := make([]string, 0, len(actors)), make([]string, 0, len(actors))
		for _, actor := range actors {
			users = append(users, stack.ids.User(actor))
			pills = append(pills, `<a href="https://matrix.to/#/`+stack.ids.User(actor)+`">`+stack.ids.User(actor)+`</a>`)
		}
		raw, err := json.Marshal(map[string]any{"msgtype": "m.text", "body": strings.Join(users, " ") + ": " + text,
			"format": "org.matrix.custom.html", "formatted_body": strings.Join(pills, " ") + ": " + text,
			"m.mentions": map[string][]string{"user_ids": users}})
		require.NoError(t, err)
		return raw
	}

	event := stack.send(t, room, "q6-group-mention", elementMention("group mention", mentioned, mixed, stranger, sender, quiet, optedOut, org), http.StatusOK)
	intake(room)
	id := outboxID(room)
	_, err = store.MaterializeNotification(ctx, id, origin)
	require.NoError(t, err)
	const pushed = "Q6 sender mentioned you in Cut 1 probe"
	expected := map[string]string{eventPush(mentioned): pushed, eventPush(quiet): pushed, eventPush(other): "Q6 sender sent a message"}
	require.Equal(t, expected, deliveries(id), "the mention is no push or e-mail of its own: the message's one push to each browser carries it")
	var path, label string
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload->>'url',payload->>'purpose' FROM notification_delivery
		WHERE outbox_id=$1 AND recipient_id=$2 AND purpose=$3 AND channel='push'`, id, mentioned, kind.ChatPusherPurpose).Scan(&path, &label))
	require.Equal(t, "/?chat="+room.String(), path)
	require.Equal(t, kind.ChatMentionPurpose, label, "labelled as the mention it is")
	for _, actor := range []uuid.UUID{mentioned, mixed, quiet} {
		read := string(inbox(actor))
		require.Equal(t, 1, strings.Count(read, `"type":"mention"`))
		require.Contains(t, read, `"rooms":["`+room.String()+`"]`)
	}
	require.Equal(t, "Cut 1 probe", *chatName(id, mentioned))
	require.NotContains(t, string(inbox(sender)), `"type":"mention"`)
	require.Contains(t, string(inbox(stranger)), `"notifications":0`)

	fire(4)
	for _, actor := range []uuid.UUID{mentioned, mixed, other, optedOut} {
		expected[actor.String()+" "+purpose+" email"] = ""
	}
	require.Equal(t, expected, deliveries(id), "the email digest covers a mention, which sends no email itself, and no push digest follows")
	assertDigestPreview(t, ctx, pool, graph, sender, room, id, purpose, []uuid.UUID{mentioned, mixed, other, optedOut}, nil)

	t.Run("a_member_with_group_chat_off_still_gets_the_mention", func(t *testing.T) {
		found := deliveries(id)
		require.NotContains(t, found, quiet.String()+" mention email")
		require.Equal(t, pushed, found[eventPush(quiet)])
		require.NotContains(t, found, quiet.String()+" "+purpose+" email")
		require.Equal(t, 1, strings.Count(string(inbox(quiet)), `"type":"mention"`))
	})
	t.Run("a_member_with_mentions_off_gets_only_the_digest", func(t *testing.T) {
		found := deliveries(id)
		for _, channel := range []string{"email", "push"} {
			require.NotContains(t, found, optedOut.String()+" mention "+channel)
		}
		require.NotContains(t, string(inbox(optedOut)), `"type":"mention"`)
		require.Contains(t, found, optedOut.String()+" "+purpose+" email")
	})
	t.Run("an_organisation_admin_gets_no_mention", func(t *testing.T) {
		var count int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
			WHERE outbox_id=$1 AND (purpose='organization_mention' OR purpose='mention' AND recipient_id=$2)`, id, other).Scan(&count))
		require.Zero(t, count)
		require.NotContains(t, string(inbox(other)), `"type":"organization_mention"`)
		require.NotContains(t, string(inbox(other)), `"type":"mention"`)
	})

	stack.send(t, room, "q6-group-after-mention", []byte(`{"msgtype":"m.text","body":"ordinary group message"}`), http.StatusOK)
	intake(room)
	id = outboxID(room)
	fire(4)
	counts := deliveries(id)
	require.Len(t, counts, 7, "four e-mail digests and three pushes")
	for _, actor := range []uuid.UUID{mentioned, other, quiet} {
		require.Equal(t, "Q6 sender sent a message", counts[eventPush(actor)], "an ordinary message is pushed as one, to the mentioned too")
	}

	stack.redact(t, room, event, "q6-remove-group-mention")
	intake(room)
	for _, actor := range []uuid.UUID{mentioned, mixed, quiet} {
		require.NotContains(t, string(inbox(actor)), `"type":"mention"`)
	}

	unnamed := convRoom(t, pool, sender, mentioned, false)
	_, err = pool.Exec(ctx, `UPDATE profile SET display_name=NULL WHERE entity_id=$1`, unnamed)
	require.NoError(t, err)
	stack.send(t, unnamed, "q6-unnamed-group-mention", elementMention("unnamed group mention", mentioned), http.StatusOK)
	intake(unnamed)
	id = outboxID(unnamed)
	_, err = store.MaterializeNotification(ctx, id, origin)
	require.NoError(t, err)
	require.Equal(t, "Q6 sender mentioned you in a group chat", deliveries(id)[eventPush(mentioned)])
	require.Nil(t, chatName(id, mentioned), "an unnamed group sends no chat name")
}

func textPairs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) map[string]string {
	t.Helper()
	rows, err := pool.Query(ctx, query, args...)
	require.NoError(t, err)
	defer rows.Close()
	found := make(map[string]string)
	for rows.Next() {
		var key, value string
		require.NoError(t, rows.Scan(&key, &value))
		found[key] = value
	}
	require.NoError(t, rows.Err())
	return found
}

// A preview narrowed to the digest purpose lists only the recipients intake keeps on it.
func assertDigestPreview(t *testing.T, ctx context.Context, pool *pgxpool.Pool, graph http.Handler, operator, room uuid.UUID,
	outbox int64, purpose string, email, push []uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, operator)
	require.NoError(t, err)
	var payload json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM outbox WHERE id=$1`, outbox).Scan(&payload))
	body, err := json.Marshal(map[string]any{
		"query": `query($event: NotificationRecipientsInput!) {
 notificationRecipients(eventData:$event) { emailRecipients{id} inAppRecipients{id} pushRecipients{id} }
}`,
		"variables": map[string]any{"event": map[string]any{"sourceKind": kind.ChatNotificationSourceKind,
			"entityId": room, "purpose": purpose, "context": payload}},
	})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: operator, Effective: operator}),
		http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	graph.ServeHTTP(response, request)
	require.NotContains(t, response.Body.String(), `"errors"`)
	var answer struct {
		Data struct {
			NotificationRecipients map[string][]struct{ ID uuid.UUID }
		}
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
	for field, want := range map[string][]uuid.UUID{"emailRecipients": email, "inAppRecipients": nil, "pushRecipients": push} {
		var listed []uuid.UUID
		for _, face := range answer.Data.NotificationRecipients[field] {
			listed = append(listed, face.ID)
		}
		require.ElementsMatch(t, want, listed, field)
	}
}

func verifyContentRoomNotifications(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *postgres.Store,
	stack matrixMediaStack, article, space, recipient uuid.UUID, intake func(uuid.UUID), inbox func(uuid.UUID) []byte) {
	t.Helper()
	replyRoom := func(parent uuid.UUID, contentKind string, calendar bool) uuid.UUID {
		t.Helper()
		var subject, room uuid.UUID
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,starts_on)
				VALUES(create_entity_with_profile('post',$1,$2,'Another subject',p_created_by=>$3),$4::text::authz_entity_kind,
					CASE WHEN $5::boolean THEN '2026-12-01'::date END) RETURNING id`,
				parent, "room-notice-"+uuid.NewString(), recipient, contentKind, calendar).Scan(&subject); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
				VALUES(create_entity_with_profile('room',$1,NULL,'Another subject',p_created_by=>$2),'comments') RETURNING id`, subject, recipient).Scan(&room)
		}))
		return room
	}
	responseRoom := replyRoom(article, "text", false)
	calendarRoom := replyRoom(space, "event", true)
	forum := peekForumRoom(t, pool, recipient)
	_, err := pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,true,true,true FROM attribute_type WHERE kind='notification' AND name IN
		('space_collaboration_callout_post_contribution_comment','space_community_calendar_events','platform_forum_discussion_comment')`, recipient)
	require.NoError(t, err)
	delivered := map[string]bool{}
	var delivering sync.Mutex // the drain sends each delivery on its own
	delivery := &app.NotificationDeliveryWorker{Store: store, Policy: app.NotificationDeliveryPolicy{Attempts: 5, MaxAgeSeconds: 86400},
		Send: func(_ context.Context, row app.NotificationDelivery) error {
			delivering.Lock()
			defer delivering.Unlock()
			if row.Recipient != nil && *row.Recipient == recipient {
				delivered[row.Purpose+":"+row.Channel] = true
			}
			return nil
		}}
	var tracks int
	for _, test := range []struct {
		room    uuid.UUID
		purpose string
	}{
		{responseRoom, "space_collaboration_callout_post_contribution_comment"},
		{calendarRoom, "space_community_calendar_events"},
		{forum, "platform_forum_discussion_comment"},
	} {
		message := stack.send(t, test.room, "notice-"+test.purpose, []byte(`{"msgtype":"m.text","body":"This is a comment"}`), http.StatusOK)
		intake(test.room)
		require.Contains(t, string(inbox(recipient)), `"type":"`+test.purpose+`"`)
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
			WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.recipient_id=$3 AND d.channel='email' AND d.payload IS NOT NULL`,
			test.room, test.purpose, recipient).Scan(&tracks))
		require.Equal(t, 1, tracks, test.purpose)
		if test.room == forum {
			require.NoError(t, delivery.Drain(ctx))
			require.True(t, delivered[test.purpose+":email"])
		}
		stack.redact(t, test.room, message, "remove-"+test.purpose)
		intake(test.room)
		require.NotContains(t, string(inbox(recipient)), `"type":"`+test.purpose+`"`)
		if test.room != forum {
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
				WHERE o.aggregate_id=$1 AND d.purpose=$2 AND d.channel='email' AND d.state='suppressed' AND d.outcome='source_removed'`,
				test.room, test.purpose).Scan(&tracks))
			require.Equal(t, 1, tracks)
		}
	}
}

// muteRuleBody is the room override push rule a stock client writes to mute a room (#453).
func muteRuleBody(roomID string) []byte {
	return fmt.Appendf(nil, `{"actions":["dont_notify"],"conditions":[{"kind":"event_match","key":"room_id","pattern":%q}]}`, roomID)
}
