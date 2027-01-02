package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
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
	count := func(room uuid.UUID) [2]int64 {
		t.Helper()
		counts, err := readValue(viewerCtx, store, func(ctx context.Context, bound *BoundStore) (map[[2]uuid.UUID]unreadCount, error) {
			return bound.readUnread(ctx, viewer, []uuid.UUID{room}, sqlc.NativeSyncUnreadParams{CallTypes: app.MatrixCallTypes})
		})
		require.NoError(t, err)
		total := counts[[2]uuid.UUID{room, uuid.Nil}]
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
	t.Run("an edit or reaction of a thread reply is in its thread, of a thread root in the main lane", func(t *testing.T) {
		room := create(viewer, member)
		event := func(name string, root, relation *uuid.UUID, payload string) uuid.UUID {
			t.Helper()
			at++
			var id uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,relation_id,relation_kind,payload)
 SELECT $1,$2,id,$3,$4,$5,CASE WHEN $5::uuid IS NOT NULL THEN name END,$6::jsonb || '{"refs":{"actors":[],"subjects":[]}}' FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name=$7 RETURNING id`, room, at, admin, root, relation, payload, name).Scan(&id))
			return id
		}
		root := event("text", nil, nil, `{"body":"root"}`)
		_, err := pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts) VALUES ($1,$2,'receipt','unthreaded',$3,$4)`,
			room, viewer, root, at)
		require.NoError(t, err)
		reply := event("text", &root, nil, `{"body":"reply"}`)
		event("replace", nil, &reply, `{"body":"reply, edited"}`)
		reaction := event("reaction", nil, &reply, `{"key":"+1"}`)
		event("reaction", nil, &root, `{"key":"+1"}`)
		settings(func(s *kind.PushSettings) {
			s.Enabled = map[string]bool{"override/.m.rule.suppress_edits": false}
			s.Actions = map[string]json.RawMessage{"override/.m.rule.reaction": notify}
		})
		require.Equal(t, [2]int64{4, 0}, count(room))
		threads, err := readValue(viewerCtx, store, func(ctx context.Context, bound *BoundStore) (map[[2]uuid.UUID]unreadCount, error) {
			return bound.readUnread(ctx, viewer, []uuid.UUID{room}, sqlc.NativeSyncUnreadParams{ByThread: true, CallTypes: app.MatrixCallTypes})
		})
		require.NoError(t, err)
		require.Equal(t, int64(3), threads[[2]uuid.UUID{room, root}].Notifications, "the reply, its edit and its reaction")
		_, err = pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts) VALUES ($1,$2,'receipt',$3,$4,$5)`,
			room, viewer, "root:"+root.String(), reaction, at-1)
		require.NoError(t, err)
		require.Equal(t, [2]int64{1, 0}, count(room), "the thread receipt clears the thread; the root's reaction stays unread")
		settings(func(*kind.PushSettings) {})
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
		write(room, admin, "call_notify", map[string]any{"type": app.MatrixRTCNotification, "content": map[string]any{"notification_type": "ring"}})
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
		settings(func(s *kind.PushSettings) { s.Enabled = map[string]bool{"override/.m.rule.master": true} })
		require.Equal(t, [2]int64{0, 0}, count(room), "a silent master rule stops it")
		settings(func(*kind.PushSettings) {})
		level(room, app.MatrixMutedTag, &app.MatrixRoomTag{})
		require.Equal(t, [2]int64{0, 0}, count(room), "so does a mute")
	})
}
