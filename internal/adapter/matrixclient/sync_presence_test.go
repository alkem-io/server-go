package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

const presenceTestWait = 30 * time.Second

// presenceStoreFixture is the stored presence, under a rule by which everyone but unknown actors is visible.
type presenceStoreFixture struct {
	actors map[uuid.UUID]app.MatrixPresence
	reads  atomic.Int32
	err    error
	set    []string // what PUT stored: the mode and the status text
}

func (f *presenceStoreFixture) SetMatrixPresence(_ context.Context, mode, text string, _ time.Duration) error {
	f.set = append(f.set, mode, text)
	return f.err
}

func (f *presenceStoreFixture) MatrixPresenceVisible(_ context.Context, actor uuid.UUID) (bool, error) {
	_, known := f.actors[actor]
	return known, f.err
}

func (f *presenceStoreFixture) ReadMatrixPresence(_ context.Context, actors []uuid.UUID, _ time.Duration) ([]app.MatrixPresence, error) {
	f.reads.Add(1)
	out := make([]app.MatrixPresence, len(actors))
	for i, actor := range actors {
		out[i] = f.actors[actor]
	}
	return out, f.err
}

func (f *presenceStoreFixture) show(actor uuid.UUID, mode, status string) {
	f.actors[actor] = app.MatrixPresence{Actor: actor, Mode: mode, Status: status, LastActive: time.Now()}
}

// presenceWorld is a viewer who shares the listed room with two peers.
type presenceWorld struct {
	t           *testing.T
	ids         MatrixIDs
	http        http.Handler
	store       *presenceStoreFixture
	wakes       slidingTestWake
	deliveries  slidingDeliveryFixture
	tokens      *SyncTokens
	viewer      uuid.UUID
	peer, other uuid.UUID
}

func presenceTest(t *testing.T, run func(*testing.T, *presenceWorld)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, viewer := platformEntryContext()
		tokens, err := NewSyncTokens(make([]byte, 32))
		require.NoError(t, err)
		w := &presenceWorld{t: t, ids: MatrixIDs{Server: "fixture.test", System: uuid.New()}, viewer: viewer.ActorID, peer: uuid.New(), other: uuid.New(),
			wakes: make(slidingTestWake, 1), tokens: tokens, deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)},
			store: &presenceStoreFixture{actors: make(map[uuid.UUID]app.MatrixPresence)}}
		for _, actor := range []uuid.UUID{w.viewer, w.peer, w.other} {
			w.store.actors[actor] = app.MatrixPresence{Actor: actor, Mode: "offline"}
		}
		room := uuid.New()
		reader := &slidingReaderFixture{viewer: w.viewer, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"},
			rooms:  []app.ConversationSyncRoom{{ID: room, Activity: 1, IsConversation: true}},
			joined: map[uuid.UUID][]uuid.UUID{room: {w.viewer, w.peer, w.other}}}
		routes := &SyncRoutes{Envelopes: Envelopes{IDs: w.ids}, Tokens: tokens, Logger: zap.NewNop(), MaxTimeout: presenceTestWait,
			MaxRequestBytes: 65536, Deliveries: w.deliveries, Presence: w.store}
		router := chi.NewRouter()
		Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: func(r chi.Router) {
			routes.Sliding(r, reader, w.wakes, nil)
			routes.ConversationStrictRoutes(reader, w.wakes)(r)
		}})
		w.http = router
		run(t, w)
	})
}

func (w *presenceWorld) do(method, path, body string, status int) []byte {
	w.t.Helper()
	res := httptest.NewRecorder()
	w.http.ServeHTTP(res, httptest.NewRequest(method, "/_matrix/client"+path, strings.NewReader(body)))
	require.Equal(w.t, status, res.Code, res.Body.String())
	return res.Body.Bytes()
}

const (
	presenceList     = `"lists":{"chats":{"ranges":[[0,9]]}}`
	presenceListed   = `{` + presenceList + `,"extensions":{"org.continuwuity.presence_v2.msc4559.presence":{"enabled":true}}}`
	presenceUnlisted = `{` + presenceList + `,"extensions":{"org.continuwuity.presence_v2.msc4559.presence":{"enabled":true,"lists":[]}}}`
)

// sliding serves one sliding sync and returns its presence extension section, or nil without one.
func (w *presenceWorld) sliding(pos, query, body string) (string, json.RawMessage) {
	w.t.Helper()
	var reply slidingTestReply
	path := slidingSyncPath + "?pos=" + url.QueryEscape(pos) + query
	require.NoError(w.t, json.Unmarshal(w.do(http.MethodPost, path, body, http.StatusOK), &reply))
	require.NotContains(w.t, reply.Extensions, "presence")
	return reply.Pos, reply.Extensions[presenceExtension]
}

// updates is the JSON of an extension section with the given updates by actor.
func (w *presenceWorld) updates(byActor map[uuid.UUID]string) string {
	entries := make([]string, 0, len(byActor))
	for actor, update := range byActor {
		entries = append(entries, `"`+w.ids.User(actor)+`":`+update)
	}
	return `{"user_ids":{` + strings.Join(entries, ",") + `}}`
}

// The request is MSC4559's example; the updates are as ruma serializes them: {} is offline without a status
// (ruma presence_update_defaults), and a user who is offline without one when first seen is not sent at all.
func TestSlidingPresenceExtensionFollowsMSC4559(t *testing.T) {
	presenceTest(t, func(t *testing.T, w *presenceWorld) {
		w.store.show(w.peer, "online", "In a workshop")
		w.store.show(w.viewer, "unavailable", "")
		pos, sent := w.sliding("", "", `{`+presenceList+`}`)
		require.Nil(t, sent, "the extension is off")
		_, sent = w.sliding("", "", `{`+presenceList+`,"extensions":{"presence":{"enabled":true}}}`)
		require.Nil(t, sent, "the key MSC4559 replaces gets nothing")
		require.Zero(t, w.store.reads.Load())
		_, sent = w.sliding("", "", `{`+presenceList+`,"extensions":{"org.continuwuity.presence_v2.msc4559.presence":`+
			`{"enabled":true,"lists":["rooms","dms"],"rooms":["!milkshake-enjoyers:example.tld"]}}}`)
		require.JSONEq(t, w.updates(map[uuid.UUID]string{w.viewer: `{"presence":"unavailable"}`}), string(sent),
			"a room outside the extension's lists shows nobody but the requester")

		pos, sent = w.sliding(pos, "", presenceListed)
		require.JSONEq(t, w.updates(map[uuid.UUID]string{w.viewer: `{"presence":"unavailable"}`,
			w.peer: `{"presence":"online","status":{"msg":"In a workshop"}}`}), string(sent))
		w.store.show(w.peer, "online", "In a workshop")
		pos, sent = w.sliding(pos, "", presenceListed)
		require.Nil(t, sent, "more activity of an online peer is no update")

		w.store.show(w.other, "online", "")
		w.store.show(w.peer, "offline", "")
		for range 2 { // a client that reuses pos is sent the unacknowledged updates again
			_, sent = w.sliding(pos, "", presenceListed)
			require.JSONEq(t, w.updates(map[uuid.UUID]string{w.peer: `{}`, w.other: `{"presence":"online"}`}), string(sent))
		}
	})
}

// A user who leaves the visible user set, by a room leaving scope or the extension being disabled, keeps what was sent
// for them: they are not sent again on their return unless they changed.
func TestSlidingPresenceKeepsWhatTheConnectionWasSent(t *testing.T) {
	presenceTest(t, func(t *testing.T, w *presenceWorld) {
		w.store.show(w.peer, "online", "In a workshop")
		pos, sent := w.sliding("", "", presenceListed)
		require.Contains(t, string(sent), w.ids.User(w.peer))
		for _, away := range []string{presenceUnlisted, `{` + presenceList + `}`} {
			pos, sent = w.sliding(pos, "", away)
			require.Nil(t, sent)
			pos, sent = w.sliding(pos, "", presenceListed)
			require.Nil(t, sent, "nothing changed since it was sent")
		}
		pos, _ = w.sliding(pos, "", presenceUnlisted)
		w.store.show(w.peer, "unavailable", "In a workshop")
		_, sent = w.sliding(pos, "", presenceUnlisted)
		require.Nil(t, sent, "a user outside the visible user set is never sent")
		pos, sent = w.sliding(pos, "", presenceListed)
		require.JSONEq(t, w.updates(map[uuid.UUID]string{w.peer: `{"presence":"unavailable","status":{"msg":"In a workshop"}}`}), string(sent))
		_, sent = w.sliding(pos, "", `{`+presenceList+`,"io.alkemio.rooms":["`+w.ids.Room(uuid.New())+`"],"extensions":{"org.continuwuity.presence_v2.msc4559.presence":{"enabled":true}}}`)
		require.Nil(t, sent, "a changed room set restarts the connection on the server alone")
		_, sent = w.sliding("", "", presenceListed)
		require.Contains(t, string(sent), w.ids.User(w.peer), "a new connection is sent everyone present")
	})
}

func TestPresenceChangeWaitsForTheNextResponse(t *testing.T) {
	presenceTest(t, func(t *testing.T, w *presenceWorld) {
		pos, _ := w.sliding("", "", presenceListed)
		w.store.reads.Store(0)
		poll := func() <-chan json.RawMessage {
			answered := make(chan json.RawMessage, 1)
			go func() {
				next, sent := w.sliding(pos, "&timeout=30000", presenceListed)
				pos = next
				answered <- sent
			}()
			synctest.Wait()
			return answered
		}
		waiting := poll()
		w.store.show(w.peer, "online", "")
		w.wakes <- true // a stream wake without an event for this connection
		time.Sleep(presenceTestWait - time.Second)
		synctest.Wait()
		require.Empty(t, waiting, "a presence change ends no long poll")
		require.Zero(t, w.store.reads.Load(), "neither the start of a poll nor a wake reads presence")
		time.Sleep(time.Second)
		require.JSONEq(t, w.updates(map[uuid.UUID]string{w.peer: `{"presence":"online"}`}), string(<-waiting), "the timeout's response carries it")
		require.EqualValues(t, 1, w.store.reads.Load())
		waiting = poll()
		time.Sleep(presenceTestWait)
		require.Nil(t, <-waiting, "a timeout without a change sends no presence")
	})
}

// GET answers as ruma's get_presence serializes a response: the spec's fields, and MSC4532's status beside status_msg.
func TestPresenceStatusAnswersForVisibleActors(t *testing.T) {
	presenceTest(t, func(t *testing.T, w *presenceWorld) {
		get := func(actor string, status int) string {
			t.Helper()
			path := "/v3/presence/" + url.PathEscape(actor) + "/status?org.continuwuity.presence_v2.msc4532.revised_presence=true"
			return string(w.do(http.MethodGet, path, "", status))
		}
		w.store.show(w.peer, "online", "In a workshop")
		time.Sleep(5 * time.Second)
		require.JSONEq(t, `{"presence":"online","last_active_ago":5000,"currently_active":true,"status_msg":"In a workshop",`+
			`"org.continuwuity.presence_v2.msc4532.status":{"msg":"In a workshop"}}`, get(w.ids.User(w.peer), http.StatusOK))
		w.store.show(w.peer, "unavailable", "")
		require.JSONEq(t, `{"presence":"unavailable","last_active_ago":0,"currently_active":false}`, get(w.ids.User(w.peer), http.StatusOK))
		require.JSONEq(t, `{"presence":"offline"}`, get(w.ids.User(w.viewer), http.StatusOK))
		require.Contains(t, get(w.ids.User(uuid.New()), http.StatusForbidden), `"M_FORBIDDEN"`)
		require.Contains(t, get("@someone:elsewhere.test", http.StatusBadRequest), `"M_INVALID_PARAM"`)

		w.store.err = context.DeadlineExceeded
		get(w.ids.User(w.peer), http.StatusInternalServerError)
		get(w.ids.User(w.viewer), http.StatusInternalServerError)
		w.do(http.MethodPost, slidingSyncPath, presenceListed, http.StatusInternalServerError)
	})
}

// A sync and PUT take the specification's states and MSC4532's, mapped as ruma maps them, and refuse any other, as
// Synapse does. PUT reads the status from status_msg or MSC4532's status object.
func TestPresenceTakesMSC4532States(t *testing.T) {
	presenceTest(t, func(t *testing.T, w *presenceWorld) {
		stored := func(pos string) string {
			t.Helper()
			var cursor conversationCursor
			require.NoError(t, w.tokens.open(pos, slidingPosition, &cursor))
			var delivery struct {
				Presence string `json:"presence"`
			}
			require.NoError(t, json.Unmarshal(w.deliveries.rows[cursor.Delivery], &delivery))
			return delivery.Presence
		}
		for requested, mode := range map[string]string{"org.continuwuity.presence_v2.msc4532.active": "online",
			"org.continuwuity.presence_v2.msc4532.idle": "unavailable", "org.continuwuity.presence_v2.msc4532.busy": "unavailable",
			"online": "online", "unavailable": "unavailable", "offline": ""} {
			pos, _ := w.sliding("", "", `{`+presenceList+`,"set_presence":"`+requested+`"}`)
			require.Equal(t, mode, stored(pos), requested)
			pos, _ = w.sliding("", "&set_presence="+url.QueryEscape(requested), `{`+presenceList+`}`)
			require.Equal(t, mode, stored(pos), requested)
		}
		for _, requested := range []string{"busy", "", "org.continuwuity.presence_v2.msc4532.unknown"} {
			for _, refused := range []string{
				string(w.do(http.MethodPost, slidingSyncPath, `{`+presenceList+`,"set_presence":"`+requested+`"}`, http.StatusBadRequest)),
				string(w.do(http.MethodPost, slidingSyncPath+"?set_presence="+url.QueryEscape(requested), `{`+presenceList+`}`, http.StatusBadRequest)),
				string(w.do(http.MethodGet, "/v3/sync?set_presence="+url.QueryEscape(requested), "", http.StatusBadRequest)),
			} {
				require.Contains(t, refused, `"M_INVALID_PARAM"`, requested)
			}
		}

		put := func(body string, status int) {
			t.Helper()
			w.do(http.MethodPut, "/v3/presence/"+url.PathEscape(w.ids.User(w.viewer))+"/status", body, status)
		}
		put(`{"presence":"org.continuwuity.presence_v2.msc4532.busy","status_msg":"Partying like it's 2023!",`+
			`"org.continuwuity.presence_v2.msc4532.status":{"msg":"Partying like it's 2023!"}}`, http.StatusOK)
		put(`{"presence":"org.continuwuity.presence_v2.msc4532.active","org.continuwuity.presence_v2.msc4532.status":{"msg":"Back"}}`, http.StatusOK)
		put(`{"presence":"offline"}`, http.StatusOK)
		put(`{"presence":"busy"}`, http.StatusBadRequest)
		require.Equal(t, []string{"unavailable", "Partying like it's 2023!", "online", "Back", "", ""}, w.store.set)
	})
}
