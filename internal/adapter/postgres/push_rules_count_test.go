package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The counts are the reader's push rules decided on each unread event, one decision per group of alike events (#375):
// every default rule by its conditions and the person's changes to it, keywords, the room rule and the mute.
func TestUnreadCountsFollowTheReadersPushRules(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	admin, viewer, member := creationTestActors(t, pool)
	adminCtx, viewerCtx := conversationCreateActor(ctx, admin), conversationCreateActor(ctx, viewer)
	_, err := pool.Exec(ctx, `UPDATE profile SET display_name='Ada Lovelace' WHERE entity_id=$1`, viewer)
	require.NoError(t, err)
	conversations := app.ConversationService{Rooms: store}
	create := func(actors ...uuid.UUID) uuid.UUID {
		t.Helper()
		id, err := conversations.CreateConversation(adminCtx, app.CreateConversationInput{Invitees: actors})
		require.NoError(t, err)
		return id
	}
	at := int64(0)
	write := func(room, sender uuid.UUID, name string, payload map[string]any) {
		t.Helper()
		at++
		payload["refs"] = map[string]any{"actors": []uuid.UUID{}, "subjects": []uuid.UUID{}}
		raw, _ := json.Marshal(payload)
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,$4 FROM attribute_type WHERE namespace='native' AND kind='message' AND name=$5`, room, at, sender, raw, name)
		require.NoError(t, err)
	}
	text := func(room, sender uuid.UUID, body string, mentions map[string]any) {
		t.Helper()
		payload := map[string]any{"body": body}
		if mentions != nil {
			payload["mentions"] = mentions
		}
		write(room, sender, "text", payload)
	}
	// unread counts the room as a sync does, reading the reader's state of it first.
	unread := func(room uuid.UUID, byThread bool) map[[2]uuid.UUID]unreadCount {
		t.Helper()
		counts, err := readValue(viewerCtx, store, func(ctx context.Context, bound *BoundStore) (map[[2]uuid.UUID]unreadCount, error) {
			readers, err := bound.pushReaders(ctx, []uuid.UUID{viewer}, []uuid.UUID{room})
			if err != nil {
				return nil, err
			}
			return bound.countUnread(ctx, viewer, []uuid.UUID{room}, readers, byThread, false)
		})
		require.NoError(t, err)
		return counts
	}
	count := func(room uuid.UUID) [2]int64 {
		t.Helper()
		total := unread(room, false)[[2]uuid.UUID{room, uuid.Nil}]
		return [2]int64{total.Notifications, total.Highlights}
	}
	settings := func(change func(*kind.PushSettings)) {
		t.Helper()
		require.NoError(t, store.UpdateMatrixPushSettings(viewerCtx, func(s *kind.PushSettings) error {
			*s = kind.PushSettings{}
			change(s)
			return nil
		}))
	}
	level := func(room uuid.UUID, tag string, value *app.MatrixRoomTag) {
		t.Helper()
		require.NoError(t, store.SetMatrixRoomTag(viewerCtx, room, tag, value))
	}
	notify := json.RawMessage(`["notify"]`)

	t.Run("a mention rule of notify in a mentions-only room notifies without a highlight", func(t *testing.T) {
		room := create(viewer, member)
		level(room, app.MatrixRoomRuleTag, &app.MatrixRoomTag{Actions: json.RawMessage(`[]`)})
		text(room, admin, "hello", map[string]any{"actors": []uuid.UUID{viewer}})
		text(room, admin, "chatter", map[string]any{"actors": []uuid.UUID{}})
		require.Equal(t, [2]int64{1, 1}, count(room), "the default mention rule highlights; the room rule silences the rest")
		settings(func(s *kind.PushSettings) {
			s.Actions = map[string]json.RawMessage{"override/.m.rule.is_user_mention": notify}
		})
		require.Equal(t, [2]int64{1, 0}, count(room))
		settings(func(*kind.PushSettings) {})
	})
	t.Run("a silent keyword beats a noisy room", func(t *testing.T) {
		room := create(viewer, member)
		level(room, app.MatrixRoomRuleTag, &app.MatrixRoomTag{Actions: json.RawMessage(`["notify",{"set_tweak":"sound","value":"default"}]`)})
		text(room, admin, "the launch is today", map[string]any{"actors": []uuid.UUID{}})
		require.Equal(t, [2]int64{1, 0}, count(room))
		settings(func(s *kind.PushSettings) {
			s.Content = []kind.PushRule{{ID: "launch", Enabled: true, Pattern: "launch", Actions: json.RawMessage(`[]`)}}
		})
		require.Equal(t, [2]int64{0, 0}, count(room))
		settings(func(*kind.PushSettings) {})
	})
	t.Run("a disabled rule is skipped while an enabled silent one stops", func(t *testing.T) {
		room := create(viewer, member)
		write(room, admin, "text", map[string]any{"body": "build finished", "text_type": "notice"})
		require.Equal(t, [2]int64{0, 0}, count(room), "suppress_notices stops a notice")
		settings(func(s *kind.PushSettings) { s.Enabled = map[string]bool{"override/.m.rule.suppress_notices": false} })
		require.Equal(t, [2]int64{1, 0}, count(room), "without it the notice is a message")
		settings(func(*kind.PushSettings) {})
	})
	t.Run("a mute holds under a master rule that notifies", func(t *testing.T) {
		room, open := create(viewer, member), create(viewer, member)
		text(room, admin, "hello", nil)
		text(open, admin, "hello", nil)
		level(room, app.MatrixMutedTag, &app.MatrixRoomTag{})
		settings(func(s *kind.PushSettings) {
			s.Enabled = map[string]bool{"override/.m.rule.master": true}
			s.Actions = map[string]json.RawMessage{"override/.m.rule.master": notify}
		})
		require.Equal(t, [2]int64{0, 0}, count(room))
		require.Equal(t, [2]int64{1, 0}, count(open), "the master rule notifies every other room")
		settings(func(*kind.PushSettings) {})
	})
	t.Run("the body mention rules apply only without m.mentions, @room only from a sender allowed to", func(t *testing.T) {
		room := create(viewer, member)
		text(room, admin, "ping Ada Lovelace", nil)
		require.Equal(t, [2]int64{1, 1}, count(room), "the display name highlights an event without m.mentions")
		other := create(viewer, member)
		text(other, admin, "ping Ada Lovelace", map[string]any{"actors": []uuid.UUID{}})
		require.Equal(t, [2]int64{1, 0}, count(other), "an event with m.mentions turns the display name rule off")
		settings(func(s *kind.PushSettings) { // a keyword makes the read return every body
			s.Content = []kind.PushRule{{ID: "unrelated", Enabled: true, Pattern: "unrelated", Actions: notify}}
		})
		require.Equal(t, [2]int64{1, 0}, count(other), "with every body read, m.mentions still turns it off")
		settings(func(*kind.PushSettings) {})
		fromAdmin, fromMember := create(viewer, member), create(viewer, member)
		text(fromAdmin, admin, "@room standup", nil)
		text(fromMember, member, "@room standup", nil)
		require.Equal(t, [2]int64{1, 1}, count(fromAdmin), "the room's admin may notify it")
		require.Equal(t, [2]int64{1, 0}, count(fromMember), "a member may not")
		// Only a joined member has a power level in a direct or group room: an admin whose membership lapsed no longer may.
		_, err := pool.Exec(ctx, `UPDATE credential SET expires_at=now()-interval '1 second' WHERE actor_id=$1 AND resource_id=$2`, admin, fromAdmin)
		require.NoError(t, err)
		require.Equal(t, [2]int64{1, 0}, count(fromAdmin), "a sender who left the room notifies it no more")
	})
	t.Run("notices, edits, reactions and member events count once their rules notify", func(t *testing.T) {
		room := create(viewer, member)
		write(room, admin, "text", map[string]any{"body": "deployed", "text_type": "notice"})
		write(room, admin, "replace", map[string]any{"body": "hello again"})
		write(room, admin, "reaction", map[string]any{"key": "+1"})
		write(room, admin, "member", map[string]any{"membership": "join"})
		require.Equal(t, [2]int64{0, 0}, count(room))
		settings(func(s *kind.PushSettings) {
			s.Enabled = map[string]bool{"override/.m.rule.suppress_notices": false, "override/.m.rule.suppress_edits": false}
			s.Actions = map[string]json.RawMessage{"override/.m.rule.reaction": notify, "override/.m.rule.member_event": notify}
		})
		require.Equal(t, [2]int64{4, 0}, count(room))
		settings(func(*kind.PushSettings) {})
	})
	t.Run("an edit or reaction is in its target's thread for counts and receipts, a root's own in the main lane", func(t *testing.T) {
		room := create(viewer, member)
		sent := func(sender uuid.UUID, name string, root, relation *uuid.UUID, payload string) uuid.UUID {
			t.Helper()
			at++
			var id uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,relation_id,relation_kind,payload)
 SELECT $1,$2,id,$3,$4,$5,CASE WHEN $5::uuid IS NOT NULL THEN name END,$6::jsonb || '{"refs":{"actors":[],"subjects":[]}}' FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name=$7 RETURNING id`, room, at, sender, root, relation, payload, name).Scan(&id))
			return id
		}
		event := func(name string, root, relation *uuid.UUID, payload string) uuid.UUID {
			t.Helper()
			return sent(admin, name, root, relation, payload)
		}
		// Receipts go through the Matrix receipt route and its marker writer.
		controls, kinds, err := store.MatrixReadMarks(viewerCtx)
		require.NoError(t, err)
		ids := matrixclient.MatrixIDs{Server: "test.invalid"}
		handler := &matrixclient.StateHandler{Messages: &app.NativeMessageService{Controls: controls}, ReceiptKinds: kinds,
			IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 1024}
		router := chi.NewRouter()
		matrixclient.Mount(router, matrixclient.RouteGroup{Authenticate: func(next http.Handler) http.Handler { return next },
			Routes: handler.ReadMarkerRoutes})
		receipt := func(target uuid.UUID, thread string) int {
			t.Helper()
			identity := app.MessageIdentity{DeviceID: "rules-device", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
			requestCtx := matrixclient.WithSession(app.WithMessageIdentity(viewerCtx, identity),
				matrixclient.Session{ActorID: viewer, DeviceID: identity.DeviceID, Authority: identity.Authority})
			path := "/_matrix/client/v3/rooms/" + url.PathEscape(ids.Room(room)) + "/receipt/m.read/" + url.PathEscape(matrixclient.Event(target))
			out := httptest.NewRecorder()
			router.ServeHTTP(out, httptest.NewRequestWithContext(requestCtx, http.MethodPost, path, strings.NewReader(thread)))
			return out.Code
		}
		root := event("text", nil, nil, `{"body":"root"}`)
		require.Equal(t, http.StatusOK, receipt(root, `{}`))
		reply := event("text", &root, nil, `{"body":"reply"}`)
		edit := event("replace", nil, &reply, `{"body":"reply, edited"}`)
		event("reaction", nil, &reply, `{"key":"+1"}`)
		last := event("reaction", nil, &edit, `{"key":"+1"}`) // two hops from the reply
		own := event("reaction", nil, &root, `{"key":"+1"}`)
		settings(func(s *kind.PushSettings) {
			s.Enabled = map[string]bool{"override/.m.rule.suppress_edits": false}
			s.Actions = map[string]json.RawMessage{"override/.m.rule.reaction": notify}
		})
		require.Equal(t, [2]int64{5, 0}, count(room))
		inRoot := func() int64 {
			t.Helper()
			return unread(room, true)[[2]uuid.UUID{room, root}].Notifications
		}
		require.Equal(t, int64(4), inRoot(), "the reply, its edit and both reactions")
		inThread := fmt.Sprintf(`{"thread_id":%q}`, matrixclient.Event(root))
		require.Equal(t, http.StatusBadRequest, receipt(last, `{"thread_id":"main"}`), "an event of the thread is no main-timeline event")
		require.Equal(t, http.StatusOK, receipt(last, inThread))
		require.Equal(t, [2]int64{1, 0}, count(room), "the thread receipt clears the thread; the root's reaction stays unread")
		require.Equal(t, http.StatusOK, receipt(own, inThread), "a receipt for the thread may name the root's own reaction")
		require.Equal(t, http.StatusOK, receipt(own, `{"thread_id":"main"}`))
		require.Equal(t, [2]int64{0, 0}, count(room))
		mine := sent(viewer, "text", &root, nil, `{"body":"mine"}`)
		require.Equal(t, http.StatusOK, receipt(mine, `{}`))
		reaction := event("reaction", nil, &mine, `{"key":"+1"}`)
		require.Equal(t, int64(1), inRoot(), "a parent the reader sent, before the room receipt, still places its reaction")
		require.Equal(t, http.StatusOK, receipt(reaction, inThread))
		require.Equal(t, [2]int64{0, 0}, count(room))
		// The walk follows three parents: a reaction to an edit of an edit of the reply is in the thread; one hop further
		// is in the main lane, with no terminal a thread's receipt could name.
		first := event("replace", nil, &reply, `{"body":"reply, first"}`)
		second := event("replace", nil, &first, `{"body":"reply, second"}`)
		third := event("reaction", nil, &second, `{"key":"+1"}`)
		fourth := event("reaction", nil, &third, `{"key":"+1"}`)
		require.Equal(t, int64(3), inRoot(), "three hops reach the reply")
		require.Equal(t, int64(1), unread(room, true)[[2]uuid.UUID{room, uuid.Nil}].Notifications, "a fourth hop is the main lane's")
		require.Equal(t, http.StatusBadRequest, receipt(fourth, inThread))
		require.Equal(t, http.StatusOK, receipt(fourth, `{"thread_id":"main"}`))
		require.Equal(t, http.StatusOK, receipt(third, inThread))
		require.Equal(t, [2]int64{0, 0}, count(room))
		// A thread's receipt names a root only while the root has a reply: the reply index proves the thread.
		lone := event("text", nil, nil, `{"body":"no thread yet"}`)
		loneThread := fmt.Sprintf(`{"thread_id":%q}`, matrixclient.Event(lone))
		require.Equal(t, http.StatusBadRequest, receipt(lone, loneThread), "a message without replies has no thread")
		event("text", &lone, nil, `{"body":"the first reply"}`)
		loneReaction := event("reaction", nil, ptr(event("replace", nil, &lone, `{"body":"edited root"}`)), `{"key":"+1"}`)
		require.Equal(t, http.StatusOK, receipt(loneReaction, loneThread), "the root's edit's reaction ends its walk at the root")
		settings(func(*kind.PushSettings) {})
	})
	t.Run("a group push digest leaves out a message its mention push covered", func(t *testing.T) {
		room := create(viewer, member)
		text(room, admin, "hello", nil)
		var message uuid.UUID
		at++
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,jsonb_build_object('body','hi Ada','mentions',jsonb_build_object('actors',jsonb_build_array($4::text)),
  'refs','{"actors":[],"subjects":[]}'::jsonb) FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`,
			room, at, admin, viewer).Scan(&message))
		digest := func(coverMentions bool) int64 {
			t.Helper()
			counts, err := readValue(viewerCtx, store, func(ctx context.Context, bound *BoundStore) (map[[2]uuid.UUID]unreadCount, error) {
				return bound.readUnread(ctx, viewer, []uuid.UUID{room}, coverMentions)
			})
			require.NoError(t, err)
			return counts[[2]uuid.UUID{room, uuid.Nil}].Notifications
		}
		require.Equal(t, int64(2), digest(true))
		for _, pushed := range []struct {
			state, outcome, age string
			covers              bool
		}{
			{"sending", "", "0", true}, {"sent", "", "0", true}, {"sent_unknown", "outcome_unknown", "0", true},
			{"dead_letter", "outcome_unknown", "0", true}, {"dead_letter", "exhausted", "0", false},
			{"suppressed", "endpoint_gone", "0", false}, {"sent", "", "8", false},
		} {
			_, err := pool.Exec(ctx, `WITH source AS (INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,
			 jsonb_build_object('message_id',$2::text)) RETURNING id)
			 INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,state,outcome,attempts,created_at)
			 SELECT id,'mention',$3,'actor','push',$4,NULLIF($5,''),1,now()-make_interval(days=>$6::int) FROM source`,
				room, message, viewer, pushed.state, pushed.outcome, pushed.age)
			require.NoError(t, err)
			want := int64(2)
			if pushed.covers {
				want = 1
			}
			require.Equal(t, want, digest(true), "%s %s %s days old", pushed.state, pushed.outcome, pushed.age)
			require.Equal(t, int64(2), digest(false), "the e-mail digest, a sync and the gateway count it whatever its push")
			_, err = pool.Exec(ctx, `DELETE FROM notification_delivery WHERE recipient_id=$1 AND purpose='mention'`, viewer)
			require.NoError(t, err)
		}
	})
	t.Run("a group of two matches the one-to-one rule", func(t *testing.T) {
		pair, three := create(viewer), create(viewer, member)
		text(pair, admin, "hello", nil)
		text(three, admin, "hello", nil)
		settings(func(s *kind.PushSettings) { s.Enabled = map[string]bool{"underride/.m.rule.message": false} })
		require.Equal(t, [2]int64{1, 0}, count(pair), "two joined members: room_one_to_one notifies")
		require.Equal(t, [2]int64{0, 0}, count(three))
		settings(func(*kind.PushSettings) {})
	})
	t.Run("a ring counts once whatever its mentions", func(t *testing.T) {
		room := create(viewer, member)
		write(room, admin, "call_notify", map[string]any{"type": kind.RingEventType, "content": map[string]any{"notification_type": "ring"}})
		require.Equal(t, [2]int64{1, 0}, count(room))
		level(room, app.MatrixRoomRuleTag, &app.MatrixRoomTag{Actions: json.RawMessage(`["notify",{"set_tweak":"highlight"}]`)})
		settings(func(s *kind.PushSettings) {
			s.Enabled = map[string]bool{"override/.m.rule.master": true}
			s.Actions = map[string]json.RawMessage{"override/.m.rule.master": notify}
		})
		require.Equal(t, [2]int64{1, 0}, count(room), "a loud room rule and a master rule that notifies still count it once")
		settings(func(s *kind.PushSettings) {
			s.Actions = map[string]json.RawMessage{"override/.org.matrix.msc4075.rule.rtc.invite_for_me": json.RawMessage(`[]`)}
		})
		require.Equal(t, [2]int64{1, 0}, count(room), "a silenced ring rule keeps the missed call")
		settings(func(s *kind.PushSettings) { s.Enabled = map[string]bool{"underride/.m.rule.call": false} })
		invite := create(viewer, member)
		write(invite, admin, "call_notify", map[string]any{"type": kind.MatrixCallInvite, "content": map[string]any{}})
		require.Equal(t, [2]int64{1, 0}, count(invite), "a legacy invite is a missed call as a ring is, whatever the call rule")
		settings(func(s *kind.PushSettings) { s.Enabled = map[string]bool{"override/.m.rule.master": true} })
		require.Equal(t, [2]int64{0, 0}, count(room), "a silent master rule stops it")
		require.Equal(t, [2]int64{0, 0}, count(invite))
		settings(func(*kind.PushSettings) {})
		level(room, app.MatrixMutedTag, &app.MatrixRoomTag{})
		require.Equal(t, [2]int64{0, 0}, count(room), "so does a mute")
	})
}
