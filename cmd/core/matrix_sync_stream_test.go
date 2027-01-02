package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/session"
)

const syncStreamTestPath = "/_matrix/client/unstable/io.alkemio.sync_stream"

type syncStreamEvent struct {
	Event, ID string
	Data      json.RawMessage
}

// testSyncStream reads one stream's events as a client does; a keep-alive comment arrives as the event "ping".
type testSyncStream struct {
	events chan syncStreamEvent
	header http.Header
	cancel context.CancelFunc
}

// bearer authenticates a test request as a Matrix client does; a browser tab sends its session cookie instead.
func bearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func browser(cookie *http.Cookie) func(*http.Request) {
	return func(r *http.Request) {
		r.AddCookie(cookie)
		r.Header.Set("X-Alkemio-Client", "web")
		r.Header.Set("X-Forwarded-Host", "platform.test")
	}
}

func openSyncStream(t *testing.T, base string, auth func(*http.Request), body, pos, lastEventID string) *testSyncStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+syncStreamTestPath+"?pos="+url.QueryEscape(pos), strings.NewReader(body))
	require.NoError(t, err)
	auth(request)
	request.Header.Set("Content-Type", "application/json")
	if lastEventID != "" {
		request.Header.Set("Last-Event-ID", lastEventID)
	}
	response, err := http.DefaultClient.Do(request) // #nosec G704 -- the test's own server.
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	require.Equal(t, "no-cache, no-transform", response.Header.Get("Cache-Control"))
	require.Equal(t, "no", response.Header.Get("X-Accel-Buffering"))
	stream := &testSyncStream{events: make(chan syncStreamEvent, 64), header: response.Header, cancel: cancel}
	t.Cleanup(cancel)
	go func() {
		defer close(stream.events)
		lines := bufio.NewScanner(response.Body)
		lines.Buffer(make([]byte, 1<<20), 1<<20)
		var event syncStreamEvent
		for lines.Scan() {
			line := lines.Text()
			switch {
			case strings.HasPrefix(line, ":"):
				stream.events <- syncStreamEvent{Event: "ping"}
			case strings.HasPrefix(line, "event: "):
				event.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				event.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				event.Data = json.RawMessage(strings.TrimPrefix(line, "data: "))
			case line == "" && event.Event != "":
				stream.events <- event
				event = syncStreamEvent{}
			}
		}
	}()
	return stream
}

// next is the stream's next event other than a keep-alive, within the given time.
func (s *testSyncStream) next(t *testing.T, within time.Duration) syncStreamEvent {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case event, open := <-s.events:
			require.True(t, open, "the stream closed")
			if event.Event != "ping" {
				return event
			}
		case <-deadline:
			t.Fatal("no stream event in time")
		}
	}
}

// quiet asserts that the stream sends no event other than a keep-alive for the given time.
func (s *testSyncStream) quiet(t *testing.T, during time.Duration, why string) {
	t.Helper()
	deadline := time.After(during)
	for {
		select {
		case event, open := <-s.events:
			require.True(t, open, "the stream closed: %s", why)
			require.Equal(t, "ping", event.Event, "%s: %s", why, event.Data)
		case <-deadline:
			return
		}
	}
}

// closes asserts that the stream closes without sending anything more.
func (s *testSyncStream) closes(t *testing.T, why string) {
	t.Helper()
	for deadline := time.After(3 * time.Second); ; {
		select {
		case event, open := <-s.events:
			if !open {
				return
			}
			require.Equal(t, "ping", event.Event, "%s: %s", why, event.Data)
		case <-deadline:
			t.Fatalf("the stream did not close: %s", why)
		}
	}
}

func syncStreamRooms(t *testing.T, event syncStreamEvent) map[string]json.RawMessage {
	t.Helper()
	require.Equal(t, "sync", event.Event, "%s", event.Data)
	var page struct {
		Pos   string
		Rooms map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal(event.Data, &page))
	require.Equal(t, page.Pos, event.ID, "a batch's event ID is its position")
	return page.Rooms
}

// snapshotCounter counts the conversation snapshot reads of every request over its pool.
type snapshotCounter struct{ reads atomic.Int32 }

func (c *snapshotCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationSnapshot ") {
		c.reads.Add(1)
	}
	return ctx
}

func (*snapshotCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// settledSnapshots waits until no snapshot read has come for a while, and returns how many there were.
func (s *streamTestStack) settledSnapshots(t *testing.T) int32 {
	t.Helper()
	var snapshots int32
	settled := 0
	require.Eventually(t, func() bool {
		now := s.snapshots.reads.Load()
		if now != snapshots {
			snapshots, settled = now, 0
		}
		settled++
		return settled > 10
	}, 3*time.Second, 30*time.Millisecond)
	return snapshots
}

type streamTestStack struct {
	matrixMediaStack
	f              *producerFixture
	alice, writer  uuid.UUID
	aliceSubject   uuid.UUID
	room           uuid.UUID
	server         *httptest.Server
	snapshots      *snapshotCounter
	principals     matrixMediaStackPrincipals
	catchUpPath    string
	listenersReady func(n int)
}

// newStreamTestStack starts Core's Matrix routes over a pool that counts snapshot reads, with Alice and a writer in a
// group chat; "carol" is Alice on a device whose token expires in two seconds.
func newStreamTestStack(t *testing.T) *streamTestStack {
	t.Helper()
	f := newProducerFixture(t)
	ctx := t.Context()
	alice, aSubject := convOtherActor(t, f.pool, "stream-alice", "Stream Alice")
	writer, wSubject := convOtherActor(t, f.pool, "stream-writer", "Stream Writer")
	counter := &snapshotCounter{}
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	principals := matrixMediaStackPrincipals{
		"alice":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "STREAM-ALICE"},
		"carol":    {Subject: aSubject, RequesterID: alice, EffectiveID: alice, DeviceID: "STREAM-CAROL", ExpiresAt: time.Now().Add(2 * time.Second).Unix()},
		"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "STREAM-WRITER"},
	}
	s := &streamTestStack{matrixMediaStack: newMatrixMediaStack(t, pool, principals), f: f, alice: alice, writer: writer,
		aliceSubject: aSubject, room: convRoom(t, f.pool, writer, alice, false), snapshots: counter, principals: principals,
		catchUpPath: "/_matrix/client/unstable/org.matrix.simplified_msc3575/sync"}
	s.listenersReady = func(n int) {
		require.Eventually(t, func() bool {
			var listening int
			err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND query='LISTEN "native_stream"'`).Scan(&listening)
			return err == nil && listening == n
		}, 5*time.Second, 10*time.Millisecond)
	}
	s.listenersReady(1)
	s.server = httptest.NewServer(s.core)
	t.Cleanup(s.server.Close)
	return s
}

// catchUp is the POST sliding sync a client catches up with before it opens its stream.
func (s *streamTestStack) catchUp(t *testing.T, token, body string) string {
	t.Helper()
	reply := s.call(t, s.core, http.MethodPost, s.catchUpPath, token, "application/json", []byte(body), http.StatusOK)
	var position struct{ Pos string }
	require.NoError(t, json.Unmarshal(reply, &position))
	require.NotEmpty(t, position.Pos)
	return position.Pos
}

func streamText(body string) []byte { return []byte(`{"msgtype":"m.text","body":"` + body + `"}`) }

// comparableBatch is a sliding batch without what differs between two connections that saw the same change: their
// positions and the events' ages.
func comparableBatch(t *testing.T, raw []byte) string {
	t.Helper()
	var batch map[string]any
	require.NoError(t, json.Unmarshal(raw, &batch))
	delete(batch, "pos")
	var strip func(any)
	strip = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			delete(v, "age")
			for _, nested := range v {
				strip(nested)
			}
		case []any:
			for _, nested := range v {
				strip(nested)
			}
		}
	}
	strip(batch)
	out, err := json.Marshal(batch)
	require.NoError(t, err)
	return string(out)
}

// The live sync stream (#22) delivers the batches a sliding long-poll would, as server-sent events over one response:
// its opening answers at once with nothing the catch-up sent, it then sends only news, the batch a poll of another
// connection answers for the same change, it resumes from the last event the client received, and it refuses an
// unknown position before it starts.
func TestMatrixSyncStreamDeliversSlidingBatches(t *testing.T) {
	s := newStreamTestStack(t)
	body := `{"conn_id":"tab-1","lists":{"chats":{"ranges":[[0,49]],"timeline_limit":5}}}`
	pos := s.catchUp(t, "alice", body)
	pollBody := strings.Replace(body, "tab-1", "tab-2", 1)
	polled := s.catchUp(t, "alice", pollBody)
	stream := openSyncStream(t, s.server.URL, bearer("alice"), body, pos, "")
	require.Empty(t, syncStreamRooms(t, stream.next(t, time.Second)), "the opening repeats nothing the catch-up sent")
	stream.quiet(t, 300*time.Millisecond, "an open stream sends nothing without news")

	s.send(t, s.room, "stream-1", streamText("stream one"), http.StatusOK)
	first := stream.next(t, time.Second)
	require.Contains(t, syncStreamRooms(t, first), s.ids.Room(s.room), "a message is one batch on the open stream")
	reply := s.call(t, s.core, http.MethodPost, s.catchUpPath+"?pos="+url.QueryEscape(polled), "alice", "application/json",
		[]byte(pollBody), http.StatusOK)
	require.JSONEq(t, comparableBatch(t, reply), comparableBatch(t, first.Data), "a poll over the same change answers the same batch")
	s.send(t, s.room, "stream-2", streamText("stream two"), http.StatusOK)
	second := stream.next(t, time.Second)
	require.Contains(t, syncStreamRooms(t, second), s.ids.Room(s.room), "the stream goes on after a batch")

	// A reconnect names the last event it received; Last-Event-ID wins over a stale pos in the query.
	stream.cancel()
	s.send(t, s.room, "stream-3", streamText("stream three"), http.StatusOK)
	resumed := openSyncStream(t, s.server.URL, bearer("alice"), body, pos, second.ID)
	missed := resumed.next(t, time.Second)
	require.Contains(t, syncStreamRooms(t, missed), s.ids.Room(s.room), "the message sent while the stream was down")
	require.Contains(t, string(missed.Data), "stream three")
	require.NotContains(t, string(missed.Data), "stream two", "nothing the client already received is sent again")

	refused := s.call(t, s.core, http.MethodPost, syncStreamTestPath+"?pos=unknown", "alice", "application/json",
		[]byte(body), http.StatusBadRequest)
	require.Contains(t, string(refused), `"errcode":"M_UNKNOWN_POS"`, "an unknown position is refused before the stream starts")
}

// Each change goes out once on an open stream (#22): a message, then the reader's receipt and fully-read marker, then a
// typist, then the typist's expiry are four batches. Once sent, a batch is kept only as the baseline, so the typing
// batches carry neither the message nor the markers again, and neither reads a snapshot.
func TestMatrixSyncStreamSendsEachChangeOnce(t *testing.T) {
	s := newStreamTestStack(t)
	body := `{"conn_id":"tab-1","lists":{"chats":{"ranges":[[0,49]],"timeline_limit":5}},
 "extensions":{"receipts":{"enabled":true},"account_data":{"enabled":true},"typing":{"enabled":true}}}`
	stream := openSyncStream(t, s.server.URL, bearer("alice"), body, s.catchUp(t, "alice", body), "")
	stream.next(t, time.Second)

	event := mediaStackField(t, s.call(t, s.core, http.MethodPut, "/_matrix/client/v3/rooms/"+url.PathEscape(s.ids.Room(s.room))+
		"/send/m.room.message/once-1", "uploader", "application/json", streamText("only once"), http.StatusOK), "event_id")
	message := stream.next(t, time.Second)
	require.Contains(t, string(message.Data), event)
	require.Contains(t, string(message.Data), "only once")

	marker := fmt.Appendf(nil, `{"m.fully_read":%q,"m.read":%q}`, event, event)
	s.call(t, s.core, http.MethodPost, "/_matrix/client/v3/rooms/"+url.PathEscape(s.ids.Room(s.room))+"/read_markers",
		"alice", "application/json", marker, http.StatusOK)
	markers := stream.next(t, time.Second)
	require.Contains(t, string(markers.Data), "m.fully_read")
	require.Contains(t, string(markers.Data), "m.receipt")
	require.NotContains(t, string(markers.Data), "only once", "the message is not sent again")

	snapshots := s.settledSnapshots(t) // the markers' wakes are read and answered before the typist starts
	typing := "/_matrix/client/v3/rooms/" + url.PathEscape(s.ids.Room(s.room)) + "/typing/" + url.PathEscape(s.ids.User(s.writer))
	s.call(t, s.core, http.MethodPut, typing, "uploader", "application/json", []byte(`{"typing":true,"timeout":1500}`), http.StatusOK)
	typist := stream.next(t, time.Second)
	require.Contains(t, string(typist.Data), s.ids.User(s.writer))
	expiry := stream.next(t, 3*time.Second)
	require.Contains(t, string(expiry.Data), `"user_ids":[]`)
	for _, batch := range []syncStreamEvent{typist, expiry} {
		for _, sent := range []string{event, "m.fully_read", "m.receipt", "only once"} {
			require.NotContains(t, string(batch.Data), sent, "a typing batch sends nothing that went out before")
		}
	}
	require.Equal(t, snapshots, s.snapshots.reads.Load(), "a typist and its expiry read no snapshot")
}

// One connection has one record and one stream (#22). An opening after a catch-up wakes no other stream of the actor. A
// stream opened for the connection on the other Core takes it over, and the older stream closes without a word at once; a live change reaches the stream that holds the connection, and one no
// stream holds answers 404. An expired record resets its stream, and a fresh catch-up on the same connection, before any
// sweep, starts over in the same record.
func TestMatrixSyncStreamKeepsOneRecordAndOneStreamPerConnection(t *testing.T) {
	s := newStreamTestStack(t)
	replica := httptest.NewServer(s.replica(t))
	t.Cleanup(replica.Close)
	s.listenersReady(2)
	body := `{"conn_id":"tab-1","lists":{"chats":{"ranges":[[0,0]],"timeline_limit":1}}}`
	older := openSyncStream(t, s.server.URL, bearer("alice"), body, s.catchUp(t, "alice", body), "")
	opening := older.next(t, time.Second)
	quiet := s.settledSnapshots(t)
	besideBody := strings.Replace(body, "tab-1", "tab-3", 1)
	beside := openSyncStream(t, s.server.URL, bearer("alice"), besideBody, s.catchUp(t, "alice", besideBody), "")
	beside.next(t, time.Second)
	require.Equal(t, quiet+2, s.settledSnapshots(t), "a catch-up and its opening read a snapshot each and wake no other stream")
	beside.cancel()
	newer := openSyncStream(t, replica.URL, bearer("alice"), body, "", opening.ID)
	newer.next(t, time.Second)
	older.closes(t, "the older stream is replaced")
	s.send(t, s.room, "one-stream", streamText("after the takeover"), http.StatusOK)
	require.Contains(t, string(newer.next(t, time.Second).Data), "after the takeover")

	widen := []byte(`{"lists":{"chats":{"ranges":[[0,49]],"timeline_limit":1}}}`)
	s.call(t, s.core, http.MethodPut, syncStreamTestPath+"/tab-1", "alice", "application/json", widen, http.StatusOK)
	widened := newer.next(t, time.Second)
	require.Equal(t, "sync", widened.Event, "a live change of the lists is a batch")
	missing := s.call(t, s.core, http.MethodPut, syncStreamTestPath+"/tab-9", "alice", "application/json", widen, http.StatusNotFound)
	require.Contains(t, string(missing), `"errcode":"M_NOT_FOUND"`)

	// The older stream's exit released only its own claim, so the change above reached the newer stream. A stream whose
	// client leaves releases its connection, and a change for it is then refused.
	leaving := `{"conn_id":"tab-2","lists":{"chats":{"ranges":[[0,0]],"timeline_limit":1}}}`
	gone := openSyncStream(t, s.server.URL, bearer("alice"), leaving, s.catchUp(t, "alice", leaving), "")
	gone.next(t, time.Second)
	gone.cancel()
	require.Eventually(t, func() bool {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPut, syncStreamTestPath+"/tab-2", bytes.NewReader(widen))
		request.Header.Set("Authorization", "Bearer alice")
		response := httptest.NewRecorder()
		s.core.ServeHTTP(response, request)
		return response.Code == http.StatusNotFound
	}, 3*time.Second, 20*time.Millisecond, "the connection is released once its client leaves")

	ctx := t.Context()
	epoch := func() (string, int) {
		var value string
		var rows int
		require.NoError(t, s.f.pool.QueryRow(ctx, `SELECT coalesce(max(value->>'epoch'),''), count(*) FROM entity_actor_attribute
 WHERE actor_id=$1 AND value->>'device'='STREAM-ALICE' AND value->>'client_conn_id'='tab-1'`, s.alice).Scan(&value, &rows))
		return value, rows
	}
	before, rows := epoch()
	require.Equal(t, 1, rows, "the connection has one record")
	_, err := s.f.pool.Exec(ctx, `UPDATE entity_actor_attribute SET updated_at=now()-interval '400 days'
 WHERE actor_id=$1 AND value->>'client_conn_id'='tab-1'`, s.alice)
	require.NoError(t, err)
	s.send(t, s.room, "expired", streamText("after the expiry"), http.StatusOK)
	reset := newer.next(t, time.Second)
	require.Equal(t, "reset", reset.Event)
	require.JSONEq(t, `{"reason":"expired"}`, string(reset.Data))
	newer.closes(t, "a reset closes the stream")
	// Its exit released nothing on the expired record: the last position it sent, which the record matches, stays unknown.
	stale := s.call(t, s.core, http.MethodPost, s.catchUpPath+"?pos="+url.QueryEscape(widened.ID), "alice",
		"application/json", []byte(body), http.StatusBadRequest)
	require.Contains(t, string(stale), `"errcode":"M_UNKNOWN_POS"`)
	s.catchUp(t, "alice", body)
	after, rows := epoch()
	require.Equal(t, 1, rows, "the fresh catch-up replaced the unswept record in place")
	require.NotEqual(t, before, after, "a fresh start mints a new epoch")
}

// A stream ends when its credential does (#22): a revoked device and a browser sign-out end it with signed_out at once,
// through their wakes, and a token's expiry or a browser session's due renewal with token_expired at that instant. The
// browser's reconnect then renews its cookie.
func TestMatrixSyncStreamEndsWithItsCredential(t *testing.T) {
	s := newStreamTestStack(t)
	ctx := t.Context()
	body := `{"conn_id":"tab-1","lists":{"chats":{"ranges":[[0,49]],"timeline_limit":1}}}`

	expiring := openSyncStream(t, s.server.URL, bearer("carol"), body, s.catchUp(t, "carol", body), "")
	expiring.next(t, time.Second)
	expired := expiring.next(t, 4*time.Second)
	require.Equal(t, "token_expired", expired.Event)
	require.False(t, time.Now().Before(time.Unix(s.principals["carol"].ExpiresAt, 0)), "token_expired comes at the expiry, not before")

	revoked := openSyncStream(t, s.server.URL, bearer("alice"), body, s.catchUp(t, "alice", body), "")
	revoked.next(t, time.Second)
	p := s.principals["alice"]
	require.NoError(t, s.f.store.DeviceGrants().MarkDeviceGrantRevoked(ctx, app.DeviceGrant{
		DeviceGrantRef: app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID},
		RequesterID:    p.RequesterID, EffectiveID: p.EffectiveID, Subject: p.Subject, DeviceID: p.DeviceID, State: app.DeviceGrantRevoked}))
	signedOut := revoked.next(t, time.Second)
	require.Equal(t, "signed_out", signedOut.Event)
	require.JSONEq(t, `{"reason":"revoked"}`, string(signedOut.Data))

	cookie := func(extended time.Time) (string, *http.Cookie) {
		now := time.Now()
		sid, err := s.sessions.Store.Create(ctx, &session.Session{ActorID: s.alice, Sub: s.aliceSubject, CreatedAt: extended.Unix(),
			AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ExpiresAt: now.Add(time.Hour).Unix(), AccessToken: uuid.NewString()})
		require.NoError(t, err)
		return sid, s.sessions.SessionCookie(middleware.SignSession(sid, s.sessions.Key), 3600)
	}
	browserCatchUp := func(tab *http.Cookie) string {
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, s.catchUpPath, strings.NewReader(body))
		browser(tab)(request)
		response := httptest.NewRecorder()
		s.core.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, "%s", response.Body)
		var position struct{ Pos string }
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &position))
		return position.Pos
	}
	sid, tab := cookie(time.Now())
	web := openSyncStream(t, s.server.URL, browser(tab), body, browserCatchUp(tab), "")
	web.next(t, time.Second)
	require.NoError(t, s.sessions.Store.Destroy(ctx, sid, "logout"))
	require.NoError(t, s.f.store.WakeActorSyncs(ctx, s.alice)) // what the BFF logout does after Destroy
	loggedOut := web.next(t, time.Second)
	require.Equal(t, "signed_out", loggedOut.Event)
	require.JSONEq(t, `{"reason":"logout"}`, string(loggedOut.Data))

	// Idle renewal falls due the second after half an hour (half the stack's idle window) past the last extension:
	// three seconds from now.
	_, due := cookie(time.Now().Add(-30*time.Minute + 2*time.Second))
	renewing := openSyncStream(t, s.server.URL, browser(due), body, browserCatchUp(due), "")
	last := renewing.next(t, time.Second)
	require.Empty(t, renewing.header.Values("Set-Cookie"), "nothing to renew when the stream opened")
	require.Equal(t, "token_expired", renewing.next(t, 5*time.Second).Event, "a stream cannot reissue the cookie")
	reconnected := openSyncStream(t, s.server.URL, browser(due), body, "", last.ID)
	require.NotEmpty(t, reconnected.header.Values("Set-Cookie"), "the reconnect's admission renews the cookie")
	require.Equal(t, "sync", reconnected.next(t, time.Second).Event, "and the stream goes on from its last position")
}
