package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixChatEditMentionOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	const origin = "https://platform.test"
	sent, edited := kind.ChatNotificationSourceKind, app.NativeMessageTextChangedKind
	pool := testkit.RegistryDatabase(t)
	author, authorSubject := convOtherActor(t, pool, "edit-mention-author", "Edit author")
	muted, mutedSubject := convOtherActor(t, pool, "edit-mention-muted", "Edit muted")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: authorSubject, RequesterID: author, EffectiveID: author, DeviceID: "EDIT-SEND"},
		"muted":    {Subject: mutedSubject, RequesterID: muted, EffectiveID: muted, DeviceID: "EDIT-MUTED"},
	})
	dbSource := pgscope.New(pool)
	store := postgres.NewStore(dbSource, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), dbSource, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	workerActor, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	broker := testBroker(t, runtimeStartupNATS(t))
	ctx, cancel := context.WithTimeout(app.WithActor(t.Context(), app.ActorContext{Requester: workerActor, Effective: workerActor}), 60*time.Second)
	defer cancel()
	worker := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: workerActor, Logger: zap.NewNop(), Origin: origin}
	consumer, err := broker.Consumer(ctx, "chat-edit-mention-"+uuid.NewString(), []kind.Binding{{Kind: sent}, {Kind: edited}}, worker, store, []time.Duration{time.Second})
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
			err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=ANY($1::text[]) AND aggregate_id=$2
				AND NOT notification_intake_complete`, []string{sent, edited}, room).Scan(&pending)
			return err == nil && pending == 0
		}, 5*time.Second, 20*time.Millisecond)
	}
	graph := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Notifications: &app.NotificationService{Repo: store.Notifications()},
			Subtree: &app.SubtreeService{Repository: store, Faces: store, Accounts: store}, Viewer: &app.ViewerService{Reader: store, Accounts: store}}},
		Directives: resolver.Directives(),
	}), false, false)
	inbox := func(actor uuid.UUID) string {
		t.Helper()
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}),
			http.MethodPost, "/graphql", bytes.NewBufferString(`{"query":"{notifications{edges{node{type messageText messageMediaKind payload}}}}"}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		graph.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		require.NotContains(t, response.Body.String(), `"errors"`)
		return response.Body.String()
	}
	members := func(room uuid.UUID, actors ...uuid.UUID) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT member.id,$2,'member' FROM unnest($1::uuid[]) member(id)`, actors, room)
		require.NoError(t, err)
	}
	users := func(actors []uuid.UUID) []string {
		ids := make([]string, 0, len(actors))
		for _, actor := range actors {
			ids = append(ids, stack.ids.User(actor))
		}
		return ids
	}
	original := func(room uuid.UUID, txn string) string {
		t.Helper()
		event := stack.send(t, room, txn, []byte(`{"msgtype":"m.text","body":"before the edit"}`), http.StatusOK)
		intake(room)
		return event
	}
	outbox := func(room uuid.UUID, kind string) (id int64, rows int, complete bool) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(max(id),0),count(*)::int,COALESCE(bool_and(notification_intake_complete),false)
			FROM outbox WHERE kind=$1 AND aggregate_id=$2`, kind, room).Scan(&id, &rows, &complete))
		return id, rows, complete
	}
	// As Element and client-web send it: the newly mentioned at top level, everyone mentioned in m.new_content.
	edit := func(room uuid.UUID, event, txn, body string, newly, all []uuid.UUID) int64 {
		t.Helper()
		content, err := json.Marshal(map[string]any{
			"msgtype": "m.text", "body": "* " + body, "m.mentions": map[string][]string{"user_ids": users(newly)},
			"m.new_content": map[string]any{"msgtype": "m.text", "body": body, "m.mentions": map[string][]string{"user_ids": users(all)}},
			"m.relates_to":  map[string]any{"rel_type": "m.replace", "event_id": event},
		})
		require.NoError(t, err)
		_, before, _ := outbox(room, edited)
		_, messages, _ := outbox(room, sent)
		stack.send(t, room, txn, content, http.StatusOK)
		intake(room)
		id, after, complete := outbox(room, edited)
		require.Equal(t, before+1, after, "the edit enqueues its text change")
		require.True(t, complete, "the edit was taken in by notification intake")
		_, rows, _ := outbox(room, sent)
		require.Equal(t, messages, rows, "an edit adds no message fact")
		return id
	}
	deliveries := func(id int64) map[string]string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT recipient_id::text||' '||purpose||' '||channel,COALESCE(payload->>'body','')
			FROM notification_delivery WHERE outbox_id=$1`, id)
		require.NoError(t, err)
		defer rows.Close()
		found := make(map[string]string)
		for rows.Next() {
			var key, body string
			require.NoError(t, rows.Scan(&key, &body))
			found[key] = body
		}
		require.NoError(t, rows.Err())
		return found
	}
	mentionDeliveries := func(actor uuid.UUID, push string) map[string]string {
		return map[string]string{actor.String() + " mention email": "", actor.String() + " mention push": push}
	}
	mentionSubject := func(id int64, actor uuid.UUID) string {
		t.Helper()
		var raw, message []byte
		require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
			WHERE outbox_id=$1 AND recipient_id=$2 AND purpose='mention' AND channel='email'`, id, actor).Scan(&raw))
		require.NoError(t, json.Unmarshal(raw, &message))
		parsed, err := mail.ReadMessage(bytes.NewReader(message))
		require.NoError(t, err)
		return parsed.Header.Get("Subject")
	}
	const pushed = "Edit author mentioned you in Cut 1 probe"

	t.Run("a_group_edit_notifies_the_newly_mentioned", func(t *testing.T) {
		mentioned, _ := convOtherActor(t, pool, "edit-mention-b", "Edit mentioned")
		admin, _ := convOtherActor(t, pool, "edit-mention-admin", "Edit organisation admin")
		stranger, _ := convOtherActor(t, pool, "edit-mention-stranger", "Edit stranger")
		creation := app.Creation{Repo: store}
		handle := "edit-org-" + uuid.NewString()
		org, _, err := creation.CreateOrganization(ctx, entity.PlatformID, workerActor, &handle, app.CreationProfile{Name: "Edit organization"})
		require.NoError(t, err)
		require.NoError(t, creation.AssignRole(ctx, workerActor, admin, org, "admin"))
		room := convRoom(t, pool, author, mentioned, false)
		members(room, muted, admin)
		stack.call(t, stack.core, http.MethodPut, "/_matrix/client/v3/user/"+url.PathEscape(stack.ids.User(muted))+
			"/rooms/"+url.PathEscape(stack.ids.Room(room))+"/tags/"+app.MatrixMutedTag, "muted", "application/json", []byte("{}"), http.StatusOK)
		event := original(room, "edit-group-original")
		named := []uuid.UUID{mentioned, author, stranger, org, muted}
		id := edit(room, event, "edit-group-edit", "edited group text", named, named)
		require.Equal(t, mentionDeliveries(mentioned, pushed), deliveries(id), "only the newly mentioned member who can read the unmuted chat is notified")
		require.Equal(t, "Edit author mentioned you in Cut 1 probe on Alkemio", mentionSubject(id, mentioned))
		read := inbox(mentioned)
		require.Equal(t, 1, strings.Count(read, `"type":"mention"`))
		require.Contains(t, read, `"type":"mention","messageText":"edited group text"`)
		for _, actor := range []uuid.UUID{author, admin, muted} {
			require.NotContains(t, inbox(actor), `"type":"mention"`)
		}
		require.NotContains(t, inbox(admin), `"type":"organization_mention"`)

		stack.redact(t, room, event, "edit-group-redact")
		intake(room)
		require.NotContains(t, inbox(mentioned), `"type":"mention"`, "the edit's mention goes with the message")
	})

	t.Run("an_already_mentioned_member_is_not_notified_again", func(t *testing.T) {
		first, _ := convOtherActor(t, pool, "edit-again-b", "Edit first")
		second, _ := convOtherActor(t, pool, "edit-again-c", "Edit second")
		room := convRoom(t, pool, author, first, false)
		members(room, second)
		event := original(room, "edit-again-original")
		id := edit(room, event, "edit-again-first", "mentions the first", []uuid.UUID{first}, []uuid.UUID{first})
		require.Equal(t, mentionDeliveries(first, pushed), deliveries(id))
		id = edit(room, event, "edit-again-second", "mentions both", []uuid.UUID{second}, []uuid.UUID{first, second})
		require.Equal(t, mentionDeliveries(second, pushed), deliveries(id), "only the newly mentioned member is notified")
		for _, actor := range []uuid.UUID{first, second} {
			require.Equal(t, 1, strings.Count(inbox(actor), `"type":"mention"`))
		}
	})

	t.Run("a_comment_edit_notifies_the_newly_mentioned", func(t *testing.T) {
		mentioned, _ := convOtherActor(t, pool, "edit-comment-b", "Edit commented")
		room := peekForumRoom(t, pool, author)
		event := original(room, "edit-comment-original")
		id := edit(room, event, "edit-comment-edit", "edited comment", []uuid.UUID{mentioned}, []uuid.UUID{mentioned})
		require.Equal(t, mentionDeliveries(mentioned, "Edit author mentioned you"), deliveries(id))
		read := inbox(mentioned)
		require.Equal(t, 1, strings.Count(read, `"type":"mention"`))
		require.Contains(t, read, `"type":"mention","messageText":"edited comment"`)
	})

	t.Run("the_pending_digest_leaves_out_an_edit_mention", func(t *testing.T) {
		mentioned, _ := convOtherActor(t, pool, "edit-digest-b", "Edit digest mentioned")
		other, _ := convOtherActor(t, pool, "edit-digest-c", "Edit digest other")
		room := convRoom(t, pool, author, mentioned, false)
		members(room, other)
		_, err := pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
			SELECT member.id,p.id,false,true,true FROM unnest($1::uuid[]) member(id)
			CROSS JOIN attribute_type p WHERE p.namespace='core' AND p.name='user_conversation_message_group'`, []uuid.UUID{mentioned, other})
		require.NoError(t, err)
		event := original(room, "edit-digest-original")
		id := edit(room, event, "edit-digest-edit", "edited digest text", []uuid.UUID{mentioned}, []uuid.UUID{mentioned})
		require.Equal(t, mentionDeliveries(mentioned, pushed), deliveries(id))

		_, err = pool.Exec(ctx, `UPDATE entity_actor_attribute a SET value=jsonb_set(a.value,'{quiet_until}',to_jsonb(now() - interval '1 second'))
			FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.name='notification_debounce' AND a.actor_id=ANY($1::uuid[])`,
			[]uuid.UUID{mentioned, other})
		require.NoError(t, err)
		for due := true; due; {
			due, err = store.MaterializeDueNotification(ctx, origin)
			require.NoError(t, err)
		}
		digests := func(actor uuid.UUID) map[string]string {
			t.Helper()
			rows, err := pool.Query(ctx, `SELECT channel,COALESCE(payload->>'body','') FROM notification_delivery
				WHERE recipient_id=$1 AND purpose='user_conversation_message_group'`, actor)
			require.NoError(t, err)
			defer rows.Close()
			found := make(map[string]string)
			for rows.Next() {
				var channel, body string
				require.NoError(t, rows.Scan(&channel, &body))
				found[channel] = body
			}
			require.NoError(t, rows.Err())
			return found
		}
		require.Empty(t, digests(mentioned), "the only unread message reached the member as a mention")
		require.Equal(t, map[string]string{"email": "", "push": "1 new message"}, digests(other))
	})

	// Last: it erases the shared author.
	t.Run("erasing_the_author_suppresses_the_edit_mention_delivery", func(t *testing.T) {
		mentioned, _ := convOtherActor(t, pool, "edit-erased-b", "Edit erased mentioned")
		room := convRoom(t, pool, author, mentioned, false)
		event := original(room, "edit-erased-original")
		id := edit(room, event, "edit-erased-edit", "edited before erasure", []uuid.UUID{mentioned}, []uuid.UUID{mentioned})
		require.Equal(t, mentionDeliveries(mentioned, pushed), deliveries(id))

		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by)
				VALUES($1,'user','scrub',now(),$2)`, author, workerActor); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=$1`, author)
			return err
		}))
		policy := app.NotificationDeliveryPolicy{Attempts: 5, MaxAgeSeconds: 86400}
		for {
			_, err := store.ClaimNotificationDelivery(ctx, policy)
			if errors.Is(err, domain.ErrNotFound) {
				break
			}
			require.NoError(t, err)
		}
		rows, err := pool.Query(ctx, `SELECT channel,state||' '||COALESCE(outcome,'') FROM notification_delivery WHERE outbox_id=$1`, id)
		require.NoError(t, err)
		defer rows.Close()
		claimed := make(map[string]string)
		for rows.Next() {
			var channel, state string
			require.NoError(t, rows.Scan(&channel, &state))
			claimed[channel] = state
		}
		require.NoError(t, rows.Err())
		require.Equal(t, map[string]string{"email": "suppressed source_or_actor_erased", "push": "suppressed source_or_actor_erased"}, claimed)
	})
}
