package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// matrixEditEvent is the part of a rendered client event the edit reads look at.
type matrixEditEvent struct {
	EventID        string `json:"event_id"`
	RoomID         string `json:"room_id"`
	Sender         string `json:"sender"`
	OriginServerTS *int64 `json:"origin_server_ts"`
	Content        struct {
		Body       string `json:"body"`
		NewContent struct {
			Body string `json:"body"`
		} `json:"m.new_content"`
		RelatesTo struct {
			RelType string `json:"rel_type"`
			EventID string `json:"event_id"`
		} `json:"m.relates_to"`
	} `json:"content"`
	Unsigned struct {
		RedactedBecause json.RawMessage            `json:"redacted_because"`
		Relations       map[string]json.RawMessage `json:"m.relations"`
	} `json:"unsigned"`
}

// replacement decodes the bundled m.replace event, or returns nil when there is none.
func (e matrixEditEvent) replacement(t *testing.T) *matrixEditEvent {
	t.Helper()
	raw, ok := e.Unsigned.Relations["m.replace"]
	if !ok {
		return nil
	}
	var bundled matrixEditEvent
	require.NoError(t, json.Unmarshal(raw, &bundled))
	return &bundled
}

func TestMatrixDirectRoomPartyRemovesOnlyItsOwnMessages(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	author, authorSub := convOtherActor(t, pool, "direct-author", "Direct author")
	peer, peerSub := convOtherActor(t, pool, "direct-peer", "Direct peer")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: authorSub, RequesterID: author, EffectiveID: author, DeviceID: "AUTHOR"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
	})
	room := convRoom(t, pool, author, peer, true)
	// As conversation creation leaves it: both parties administer a direct room.
	_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 SELECT actor,$2,'admin','user','room' FROM unnest($1::uuid[]) actor`, []uuid.UUID{author, peer}, room)
	require.NoError(t, err)
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room))
	put := func(token, route, body string, status int) string {
		t.Helper()
		response := stack.call(t, stack.core, http.MethodPut, path+route, token, "application/json", []byte(body), status)
		var event struct {
			EventID string `json:"event_id"`
		}
		require.NoError(t, json.Unmarshal(response, &event))
		return event.EventID
	}
	message := put("uploader", "/send/m.room.message/message", `{"msgtype":"m.text","body":"mine"}`, http.StatusOK)
	edit := put("uploader", "/send/m.room.message/edit", fmt.Sprintf(`{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, message), http.StatusOK)
	reaction := put("uploader", "/send/m.reaction/reaction", fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q,"key":"👍"}}`, message), http.StatusOK)
	for i, event := range []string{reaction, edit, message} {
		route := "/redact/" + url.PathEscape(event) + fmt.Sprintf("/remove-%d", i)
		put("peer", route, `{}`, http.StatusForbidden)
		put("uploader", route, `{}`, http.StatusOK)
	}
	answer := put("peer", "/send/m.room.message/answer", `{"msgtype":"m.text","body":"theirs"}`, http.StatusOK)
	put("uploader", "/redact/"+url.PathEscape(answer)+"/remove-answer", `{}`, http.StatusForbidden)
	put("peer", "/redact/"+url.PathEscape(answer)+"/remove-answer", `{}`, http.StatusOK)
}

func TestMatrixChatMessageEditOverHTTP(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	author, authorSub := convOtherActor(t, pool, "edit-145-author", "Edit author")
	peer, peerSub := convOtherActor(t, pool, "edit-145-peer", "Edit peer")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"uploader": {Subject: authorSub, RequesterID: author, EffectiveID: author, DeviceID: "AUTHOR"},
		"peer":     {Subject: peerSub, RequesterID: peer, EffectiveID: peer, DeviceID: "PEER"},
	})
	roomPath := func(room uuid.UUID) string {
		return "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room))
	}
	edit := func(original, body string) []byte {
		content, err := json.Marshal(map[string]any{
			"msgtype": "m.text", "body": "* " + body,
			"m.new_content": map[string]any{"msgtype": "m.text", "body": body},
			"m.relates_to":  map[string]any{"rel_type": "m.replace", "event_id": original},
		})
		require.NoError(t, err)
		return content
	}
	text := func(body string) []byte {
		content, err := json.Marshal(map[string]any{"msgtype": "m.text", "body": body})
		require.NoError(t, err)
		return content
	}
	editCount := func(original string) int {
		t.Helper()
		id, err := matrixclient.ParseEvent(original)
		require.NoError(t, err)
		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM message WHERE relation_id=$1 AND relation_kind='replace'`, id).Scan(&n))
		return n
	}
	readEvent := func(room uuid.UUID, event, token string) matrixEditEvent {
		t.Helper()
		var ev matrixEditEvent
		body := stack.call(t, stack.core, http.MethodGet, roomPath(room)+"/event/"+url.PathEscape(event), token, "", nil, http.StatusOK)
		require.NoError(t, json.Unmarshal(body, &ev))
		return ev
	}
	readContext := func(room uuid.UUID, event, token string) matrixEditEvent {
		t.Helper()
		var page struct {
			Event matrixEditEvent `json:"event"`
		}
		body := stack.call(t, stack.core, http.MethodGet, roomPath(room)+"/context/"+url.PathEscape(event)+"?limit=0", token, "", nil, http.StatusOK)
		require.NoError(t, json.Unmarshal(body, &page))
		return page.Event
	}
	singleReads := func(room uuid.UUID, event, token string) []matrixEditEvent {
		t.Helper()
		return []matrixEditEvent{readContext(room, event, token), readEvent(room, event, token)}
	}

	t.Run("blank_edit_is_refused", func(t *testing.T) {
		room := convRoom(t, pool, author, peer, false)
		original := stack.send(t, room, "blank-original", text("before"), http.StatusOK)
		for i, body := range []string{"", "   "} {
			path := roomPath(room) + fmt.Sprintf("/send/m.room.message/blank-edit-%d", i)
			response := stack.call(t, stack.core, http.MethodPut, path, "uploader", "application/json", edit(original, body), http.StatusBadRequest)
			var refusal struct {
				ErrCode string `json:"errcode"`
			}
			require.NoError(t, json.Unmarshal(response, &refusal))
			require.Equal(t, "M_INVALID_PARAM", refusal.ErrCode)
		}
		require.Nil(t, readEvent(room, original, "uploader").replacement(t))
		require.Zero(t, editCount(original))
	})

	t.Run("single_event_reads_bundle_the_newest_edit", func(t *testing.T) {
		room := convRoom(t, pool, author, peer, false)
		original := stack.send(t, room, "bundle-original", text("before"), http.StatusOK)
		first := stack.send(t, room, "bundle-first", edit(original, "first"), http.StatusOK)
		time.Sleep(2 * time.Millisecond)
		second := stack.send(t, room, "bundle-second", edit(original, "second"), http.StatusOK)
		for _, token := range []string{"peer", "uploader"} {
			for _, ev := range singleReads(room, original, token) {
				require.Equal(t, "before", ev.Content.Body)
				bundled := ev.replacement(t)
				require.NotNil(t, bundled, "%s reads no bundled replacement", token)
				require.Equal(t, second, bundled.EventID)
				require.Equal(t, stack.ids.Room(room), bundled.RoomID)
				require.Equal(t, "second", bundled.Content.NewContent.Body)
				require.Equal(t, ev.Sender, bundled.Sender)
				require.Equal(t, "m.replace", bundled.Content.RelatesTo.RelType)
				require.Equal(t, original, bundled.Content.RelatesTo.EventID)
				require.NotNil(t, bundled.OriginServerTS)
			}
		}

		stack.redact(t, room, second, "bundle-redact-second")
		removed := readEvent(room, second, "peer")
		require.NotEmpty(t, removed.Unsigned.RedactedBecause)
		require.Empty(t, removed.Content.Body+removed.Content.NewContent.Body)
		require.Equal(t, "m.replace", removed.Content.RelatesTo.RelType, "a removed edit still says what it edited")
		require.Equal(t, original, removed.Content.RelatesTo.EventID)
		for _, ev := range singleReads(room, original, "uploader") {
			bundled := ev.replacement(t)
			require.NotNil(t, bundled)
			require.Equal(t, first, bundled.EventID)
			require.Equal(t, "first", bundled.Content.NewContent.Body)
		}
		stack.redact(t, room, first, "bundle-redact-first")
		for _, ev := range singleReads(room, original, "uploader") {
			require.Nil(t, ev.replacement(t))
		}
		stack.redact(t, room, original, "bundle-redact-original")
		redacted := readEvent(room, original, "uploader")
		require.NotEmpty(t, redacted.Unsigned.RedactedBecause)
		require.Nil(t, redacted.replacement(t))
	})

	t.Run("a_room_admin_cannot_edit_another_members_message", func(t *testing.T) {
		room := convRoom(t, pool, author, peer, false)
		original := stack.send(t, room, "admin-original", text("before"), http.StatusOK)
		other := stack.send(t, room, "admin-other", text("redact me"), http.StatusOK)
		_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 VALUES($1,$2,'admin','user','room')`, peer, room)
		require.NoError(t, err)
		stack.call(t, stack.core, http.MethodPut, roomPath(room)+"/redact/"+url.PathEscape(other)+"/admin-redact",
			"peer", "application/json", []byte(`{}`), http.StatusOK)
		stack.call(t, stack.core, http.MethodPut, roomPath(room)+"/send/m.room.message/admin-edit",
			"peer", "application/json", edit(original, "hijacked"), http.StatusForbidden)
		require.Zero(t, editCount(original))
	})

	for _, direct := range []bool{true, false} {
		name := "an_edit_is_not_a_new_message_in_a_group_room"
		if direct {
			name = "an_edit_is_not_a_new_message_in_a_direct_room"
		}
		t.Run(name, func(t *testing.T) {
			room := convRoom(t, pool, author, peer, direct)
			original := stack.send(t, room, "quiet-original", text("before"), http.StatusOK)
			marker := fmt.Sprintf(`{"m.fully_read":%q,"m.read":%q}`, original, original)
			stack.call(t, stack.core, http.MethodPost, roomPath(room)+"/read_markers", "peer", "application/json", []byte(marker), http.StatusOK)
			type roomFacts struct {
				MessageCount int
				LastAt       *time.Time
				Changed      int
				TextChanged  int
			}
			facts := func() roomFacts {
				t.Helper()
				var f roomFacts
				require.NoError(t, pool.QueryRow(t.Context(), `SELECT message_count, last_message_at FROM room WHERE id=$1`, room).
					Scan(&f.MessageCount, &f.LastAt))
				require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE kind='chat.message.changed.v1'),
 count(*) FILTER (WHERE kind=$2) FROM outbox WHERE aggregate_id=$1`, room, app.NativeMessageTextChangedKind).
					Scan(&f.Changed, &f.TextChanged))
				return f
			}
			unread := func() app.ConversationUnread {
				t.Helper()
				var sync struct {
					Rooms struct {
						Join map[string]struct {
							Unread app.ConversationUnread `json:"unread_notifications"`
						} `json:"join"`
					} `json:"rooms"`
				}
				body := stack.call(t, stack.core, http.MethodGet, "/_matrix/client/v3/sync", "peer", "", nil, http.StatusOK)
				require.NoError(t, json.Unmarshal(body, &sync))
				joined, ok := sync.Rooms.Join[stack.ids.Room(room)]
				require.True(t, ok, "the peer's sync has no joined room %s", stack.ids.Room(room))
				return joined.Unread
			}

			before := facts()
			stack.send(t, room, "quiet-edit", edit(original, "after"), http.StatusOK)
			after := facts()
			require.Equal(t, before.MessageCount, after.MessageCount)
			require.Equal(t, before.LastAt, after.LastAt)
			require.Equal(t, before.Changed, after.Changed)
			require.Equal(t, before.TextChanged+1, after.TextChanged)
			require.Equal(t, app.ConversationUnread{}, unread())

			stack.send(t, room, "quiet-control", text("new"), http.StatusOK)
			control := facts()
			require.Equal(t, before.MessageCount+1, control.MessageCount)
			require.Equal(t, before.Changed+1, control.Changed)
			require.Equal(t, int64(1), unread().Notifications)
		})
	}
}
