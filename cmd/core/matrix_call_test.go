package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

func testMountedMatrixCall(t *testing.T, pool *pgxpool.Pool, handler http.Handler, ids matrixclient.MatrixIDs, room, actor uuid.UUID,
	member, peer *http.Cookie,
) {
	t.Helper()
	call := func(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), method, "https://platform.test/_matrix/client"+path, strings.NewReader(body))
		request.Header.Set("X-Alkemio-Client", "web")
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	request := func(method, path, body string, cookie *http.Cookie, status int) string {
		t.Helper()
		response := call(method, path, body, cookie)
		require.Equal(t, status, response.Code, "%s %s: %s", method, path, response.Body.String())
		return response.Body.String()
	}
	field := func(body, name string) string {
		t.Helper()
		var value map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(body), &value))
		return convJSONString(t, value[name])
	}

	path := "/v3/rooms/" + url.PathEscape(ids.Room(room))
	const join = `{"memberships":[{"application":"m.call","call_id":"","scope":"m.room","device_id":"example"}]}`
	const notify = `{"notification_type":"notification","m.mentions":{"room":true},"m.call.intent":"video"}`
	who := request(http.MethodGet, "/v3/account/whoami", "", member, http.StatusOK)
	device := field(who, "device_id")
	state := path + "/state/" + app.MatrixCallMember + "/"
	key := "_" + ids.User(actor) + "_" + device + "_m.call"
	request(http.MethodPut, state+url.PathEscape(key), join, peer, http.StatusForbidden)
	own := state + url.PathEscape(key)

	schedule := func(delay int) string {
		return field(request(http.MethodPut, fmt.Sprintf("%s?org.matrix.msc4140.delay=%d", own, delay), "{}", member, http.StatusOK), "delay_id")
	}
	update := func(id, action string, cookie *http.Cookie, status int) {
		request(http.MethodPost, "/unstable/org.matrix.msc4140/delayed_events/"+id, fmt.Sprintf(`{"action":%q}`, action), cookie, status)
	}
	id := schedule(30000)
	joined := field(request(http.MethodPut, own, join, member, http.StatusOK), "event_id")
	notifyPath := path + "/send/org.matrix.msc4075.rtc.notification/call-1"
	notice := field(request(http.MethodPut, notifyPath, notify, member, http.StatusOK), "event_id")
	require.Equal(t, notice, field(request(http.MethodPut, notifyPath, notify, member, http.StatusOK), "event_id"))
	// A call signal's mentions name local users only, as a message's do: another server's user is not this one's.
	request(http.MethodPut, path+"/send/org.matrix.msc4075.rtc.notification/call-foreign",
		fmt.Sprintf(`{"notification_type":"ring","m.mentions":{"user_ids":["@%s:foreign.example"]}}`, actor), member, http.StatusBadRequest)
	update(id, "restart", peer, http.StatusNotFound)
	update(id, "restart", member, http.StatusOK)

	initial := request(http.MethodGet, "/v3/sync", "", peer, http.StatusOK)
	require.Contains(t, initial, joined)
	require.Contains(t, initial, notice)
	require.Contains(t, initial, app.MatrixCallMember)
	require.Contains(t, initial, "org.matrix.msc4075.rtc.notification")
	slide := request(http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
		fmt.Sprintf(`{"room_subscriptions":{%q:{"timeline_limit":10,"required_state":[[%q,"*"]]}}}`,
			ids.Room(room), app.MatrixCallMember), peer, http.StatusOK)
	require.Contains(t, slide, joined)
	require.Contains(t, slide, notice)
	require.JSONEq(t, join, request(http.MethodGet, own, "", peer, http.StatusOK))

	update(id, "send", member, http.StatusOK)
	require.JSONEq(t, "{}", request(http.MethodGet, own, "", peer, http.StatusOK))
	update(id, "send", member, http.StatusNotFound)
	cancelled := schedule(30000)
	update(cancelled, "cancel", member, http.StatusOK)
	update(cancelled, "send", member, http.StatusNotFound)

	modernPrefix := "/unstable/org.matrix.msc4140"
	modernPath := modernPrefix + "/rooms/" + url.PathEscape(ids.Room(room)) + "/delayed_event/" + app.MatrixCallMember + "/close-1"
	modernBody := fmt.Sprintf(`{"delay_ms":3000,"state_key":%q,"content":{}}`, key)
	scheduled := field(request(http.MethodPut, modernPath, modernBody, member, http.StatusOK), "delay_id")
	require.Equal(t, scheduled, field(request(http.MethodPut, modernPath, modernBody, member, http.StatusOK), "delay_id"))
	request(http.MethodPost, modernPrefix+"/delayed_events/"+scheduled+"/restart", "", member, http.StatusOK)
	request(http.MethodPut, own, join, member, http.StatusOK)
	require.Eventually(t, func() bool {
		response := call(http.MethodGet, own, "", peer)
		return response.Code == http.StatusOK && strings.TrimSpace(response.Body.String()) == "{}"
	}, 6*time.Second, 50*time.Millisecond, "an abandoned call is removed when the durable delay falls due")
	history := request(http.MethodGet, path+"/messages?dir=b&limit=15", "", peer, http.StatusOK)
	require.Contains(t, history, joined)
	require.Contains(t, history, notice)
	require.Contains(t, history, app.MatrixCallMember)
	require.Contains(t, history, "org.matrix.msc4075.rtc.notification")

	{
		const rtcRing = `{"notification_type":"ring","m.mentions":{"room":true}}`
		const oldRing = `{"notify_type":"ring","m.mentions":{"room":true}}`
		send := func(event, txn, content string, cookie *http.Cookie) string {
			t.Helper()
			return field(request(http.MethodPut, path+"/send/"+event+"/"+txn, content, cookie, http.StatusOK), "event_id")
		}
		send("m.room.message", "text-with-rings", `{"msgtype":"m.text","body":"Message"}`, member)
		invite := send("m.call.invite", "invite-unread", `{"call_id":"legacy-call"}`, member)
		rtc := send("org.matrix.msc4075.rtc.notification", "rtc-ring-unread", rtcRing, member)
		older := send("org.matrix.msc4075.call.notify", "old-ring-unread", oldRing, member)
		send("org.matrix.msc4075.rtc.notification", "own-ring-ignored", rtcRing, peer)
		send("m.call.answer", "answer-ignored", `{"call_id":"legacy-call"}`, peer)
		rings := func() (n int) {
			t.Helper()
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='chat.call.ringing.v1' AND aggregate_id=$1`, room).Scan(&n))
			return n
		}
		require.Equal(t, 3, rings(), "each ring commits one ringing fact (#265); notification signals and m.call.invite commit none")
		require.Equal(t, rtc, send("org.matrix.msc4075.rtc.notification", "rtc-ring-unread", rtcRing, member))
		require.Equal(t, 3, rings(), "a retried ring commits no second fact")

		roomID := ids.Room(room)
		classicCount := func(body string, count int64) {
			t.Helper()
			var result struct {
				Rooms struct {
					Join map[string]struct {
						Unread *app.ConversationUnread `json:"unread_notifications"`
					}
				}
			}
			require.NoError(t, json.Unmarshal([]byte(body), &result))
			require.Equal(t, &app.ConversationUnread{Notifications: count}, result.Rooms.Join[roomID].Unread)
		}
		current := request(http.MethodGet, "/v3/sync?since="+url.QueryEscape(field(initial, "next_batch")), "", peer, http.StatusOK)
		classicCount(current, 4)
		var sliding struct {
			Rooms map[string]app.ConversationUnread
		}
		slidingResponse := request(http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync",
			fmt.Sprintf(`{"room_subscriptions":{%q:{"timeline_limit":0}}}`, roomID), peer, http.StatusOK)
		require.NoError(t, json.Unmarshal([]byte(slidingResponse), &sliding))
		require.Equal(t, app.ConversationUnread{Notifications: 4}, sliding.Rooms[roomID])

		// A stored redaction fixture exercises the sync reader's redaction predicate.
		rtcID, err := matrixclient.ParseEvent(rtc)
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,payload)
 SELECT $1,(SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$1),id,$2,$3,'redaction',
        '{"refs":{"actors":[],"subjects":[]}}'::jsonb
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='redaction'`, room, actor, rtcID)
		require.NoError(t, err)
		countOnly := "/v3/sync?filter=" + url.QueryEscape(`{"room":{"timeline":{"limit":0}}}`)
		classicCount(request(http.MethodGet, countOnly, "", peer, http.StatusOK), 3)
		request(http.MethodPost, path+"/receipt/m.read/"+url.PathEscape(invite), "{}", peer, http.StatusOK)
		classicCount(request(http.MethodGet, countOnly, "", peer, http.StatusOK), 1)
		request(http.MethodPost, path+"/receipt/m.read/"+url.PathEscape(older), "{}", peer, http.StatusOK)
		classicCount(request(http.MethodGet, countOnly, "", peer, http.StatusOK), 0)
	}
}
