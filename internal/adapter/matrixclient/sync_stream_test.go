package matrixclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type streamTestEvent struct{ event, id, data string }

// streamTestEvents reads a stream's events; a keep-alive comment arrives as the event "ping".
func streamTestEvents(t *testing.T, response *http.Response) <-chan streamTestEvent {
	t.Helper()
	events := make(chan streamTestEvent, 64)
	go func() {
		defer close(events)
		lines := bufio.NewScanner(response.Body)
		var event streamTestEvent
		for lines.Scan() {
			field, value, _ := strings.Cut(lines.Text(), ": ")
			switch field {
			case "":
				if strings.HasPrefix(lines.Text(), ":") {
					events <- streamTestEvent{event: "ping"}
				} else if event.event != "" {
					events <- event
					event = streamTestEvent{}
				}
			case "event":
				event.event = value
			case "id":
				event.id = value
			case "data":
				event.data = value
			}
		}
	}()
	return events
}

func nextStreamEvent(t *testing.T, events <-chan streamTestEvent, skipPings bool) streamTestEvent {
	t.Helper()
	deadline := time.After(3 * time.Second) // once: keep-alives must not extend it
	for {
		select {
		case event, open := <-events:
			require.True(t, open, "the stream closed")
			if !skipPings || event.event != "ping" {
				return event
			}
		case <-deadline:
			t.Fatal("no stream event in time")
		}
	}
}

// closedWithoutEvent asserts that the stream closes sending nothing but keep-alives.
func closedWithoutEvent(t *testing.T, events <-chan streamTestEvent) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, open := <-events:
			if !open {
				return
			}
			require.Equal(t, "ping", event.event, "a replaced stream sends nothing: %s", event.data)
		case <-deadline:
			t.Fatal("the stream did not close")
		}
	}
}

// streamDeliveries is a delivery store the stream and a live change may use at once.
type streamDeliveries struct {
	mu   sync.Mutex
	rows map[uuid.UUID][]byte
}

func (d *streamDeliveries) ReadMatrixDelivery(_ context.Context, key uuid.UUID) ([]byte, time.Time, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rows[key], time.Now().Add(time.Hour), nil
}

func (d *streamDeliveries) SaveMatrixDelivery(_ context.Context, key, replaces uuid.UUID, before, after []byte) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if string(d.rows[key]) != string(before) {
		return false, nil
	}
	if before == nil {
		delete(d.rows, replaces)
	}
	if after != nil {
		d.rows[key] = after
	}
	return true, nil
}

func (*streamDeliveries) WakeActorSyncs(context.Context, uuid.UUID) error { return nil }

// ReleaseMatrixDeliveryStream drops the stream's two fields while the record names that stream, as the statement does.
func (d *streamDeliveries) ReleaseMatrixDeliveryStream(_ context.Context, key, stream uuid.UUID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var fields map[string]json.RawMessage
	if json.Unmarshal(d.rows[key], &fields) != nil || string(fields["stream"]) != `"`+stream.String()+`"` {
		return nil
	}
	delete(fields, "stream")
	delete(fields, "selection")
	raw, err := json.Marshal(fields)
	d.rows[key] = raw
	return err
}

// edit changes, or with false removes, the stored record under a stream.
func (d *streamDeliveries) edit(t *testing.T, key uuid.UUID, change func(*expiringDelivery) bool) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	var record expiringDelivery
	require.NoError(t, json.Unmarshal(d.rows[key], &record))
	if !change(&record) {
		delete(d.rows, key)
		return
	}
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	d.rows[key] = raw
}

type streamFixture struct {
	t          *testing.T
	ids        MatrixIDs
	sess       Session
	reader     *slidingReaderFixture
	deliveries *streamDeliveries
	wakes      slidingTestWake
	server     *httptest.Server
	admissions atomic.Int32
	admit      atomic.Pointer[func() (time.Time, error)]
}

// newStreamFixture serves the sliding routes with a readmission the test steers, a 100 ms keep-alive and a 500 ms tick.
func newStreamFixture(t *testing.T, rooms ...app.ConversationSyncRoom) *streamFixture {
	t.Helper()
	keepAlive := syncStreamKeepAlive
	syncStreamKeepAlive = 100 * time.Millisecond
	t.Cleanup(func() { syncStreamKeepAlive = keepAlive })
	ctx, sess := platformEntryContext()
	f := &streamFixture{t: t, ids: MatrixIDs{Server: "fixture.test", System: uuid.New()}, sess: sess,
		deliveries: &streamDeliveries{rows: map[uuid.UUID][]byte{}}, wakes: make(slidingTestWake, 1)}
	f.reader = &slidingReaderFixture{viewer: sess.ActorID, rooms: rooms, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	f.steer(func() (time.Time, error) { return time.Time{}, nil })
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: f.ids}, Tokens: tokens, Logger: zap.NewNop(), MaxRequestBytes: 65536,
		MaxTimeout: 500 * time.Millisecond, Deliveries: f.deliveries,
		Readmit: func(context.Context, *http.Request, Session) (time.Time, error) {
			f.admissions.Add(1)
			return (*f.admit.Load())()
		}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: func(r chi.Router) { routes.Sliding(r, f.reader, f.wakes, nil) }})
	f.server = httptest.NewServer(router)
	t.Cleanup(f.server.Close)
	return f
}

func (f *streamFixture) steer(admit func() (time.Time, error)) { f.admit.Store(&admit) }

func (f *streamFixture) call(method, path, body string, status int) *http.Response {
	f.t.Helper()
	request, err := http.NewRequestWithContext(f.t.Context(), method, f.server.URL+"/_matrix/client"+path, strings.NewReader(body))
	require.NoError(f.t, err)
	response, err := f.server.Client().Do(request)
	require.NoError(f.t, err)
	require.Equal(f.t, status, response.StatusCode)
	return response
}

// catchUp is the POST a client catches up with before it opens the stream.
func (f *streamFixture) catchUp(body string) slidingTestReply {
	f.t.Helper()
	var reply slidingTestReply
	response := f.call(http.MethodPost, slidingSyncPath, body, http.StatusOK)
	require.NoError(f.t, json.NewDecoder(response.Body).Decode(&reply))
	require.NoError(f.t, response.Body.Close())
	return reply
}

func (f *streamFixture) open(body, pos string) <-chan streamTestEvent {
	f.t.Helper()
	response := f.call(http.MethodPost, syncStreamPath+"?pos="+url.QueryEscape(pos), body, http.StatusOK)
	f.t.Cleanup(func() { _ = response.Body.Close() })
	return streamTestEvents(f.t, response)
}

func (f *streamFixture) connection(conn string) uuid.UUID {
	return connectionKey(f.sess.DeviceID, conn)
}

// The stream stays in the shared wait (#22): after its opening it reads once per tick and never for a keep-alive, it
// checks its admission before every step, a wake's step reads afresh and delivers its batch, and a position of another
// cluster resets it.
func TestSyncStreamReadsOncePerTickAndRechecksEveryStep(t *testing.T) {
	room := uuid.New()
	f := newStreamFixture(t, app.ConversationSyncRoom{ID: room})
	body := fmt.Sprintf(`{"conn_id":"tab","room_subscriptions":{%q:{"required_state":[["*","*"]]}}}`, f.ids.Room(room))
	first := f.catchUp(body)
	require.Contains(t, first.Rooms, f.ids.Room(room))

	const renamed = "Renamed while streaming"
	var mu sync.Mutex
	var reads []time.Time
	var admittedBefore []int32
	f.reader.afterRead = func() { // on the stream's goroutine
		mu.Lock()
		reads = append(reads, time.Now())
		admittedBefore = append(admittedBefore, f.admissions.Load())
		n := len(reads)
		mu.Unlock()
		switch n {
		case 3: // the second tick's read; the room changes after it, and its wake comes
			f.reader.rooms[0].State.Name = renamed
			f.wakes <- true
		case 5: // the next tick's read; then a wake names another cluster's position
			f.reader.page.SystemIdentifier = 2
			f.wakes <- true
		}
	}
	events := f.open(body, first.Pos)
	opening := nextStreamEvent(t, events, false)
	require.Equal(t, "sync", opening.event, "the opening answers at once, with the client's position and lists")
	require.NotContains(t, opening.data, "m.room.create", "nothing the catch-up sent is sent again")
	require.Equal(t, "ping", nextStreamEvent(t, events, false).event, "an idle stream sends only its keep-alive")
	batch := nextStreamEvent(t, events, true)
	require.Equal(t, "sync", batch.event)
	require.Contains(t, batch.data, renamed)
	var page slidingTestReply
	require.NoError(t, json.Unmarshal([]byte(batch.data), &page))
	require.Equal(t, page.Pos, batch.id, "a batch's event ID is its position")
	reset := nextStreamEvent(t, events, true)
	require.Equal(t, streamTestEvent{event: "reset", data: `{"reason":"cluster"}`}, reset)
	_, open := <-events
	require.False(t, open, "a reset closes the stream")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, reads, 6, "opening, two ticks, the wake, a tick and the reset's wake")
	for _, tick := range []int{1, 2, 4} { // after the opening and after a delivery the stream waits before it reads
		require.GreaterOrEqual(t, reads[tick].Sub(reads[tick-1]), 450*time.Millisecond, "read %d came before its tick", tick)
	}
	require.Equal(t, []int32{0, 1, 2, 3, 4, 5}, admittedBefore, "every step after the opening rechecked the admission first")
}

// A stream's recheck ends it with the event its finding calls for (#22): a credential due for renewal sends
// token_expired at that instant, a refused admission signed_out with its reason, an expired record a reset, and a record
// another stream took closes it without an event.
func TestSyncStreamEndsAsItsRecheckFinds(t *testing.T) {
	room := uuid.New()
	f := newStreamFixture(t, app.ConversationSyncRoom{ID: room})
	body := fmt.Sprintf(`{"conn_id":"tab","room_subscriptions":{%q:{}}}`, f.ids.Room(room))
	key := f.connection("tab")

	renew := time.Now().Add(700 * time.Millisecond)
	f.steer(func() (time.Time, error) { return renew, nil })
	events := f.open(body, f.catchUp(body).Pos)
	require.Equal(t, "sync", nextStreamEvent(t, events, true).event)
	require.Equal(t, streamTestEvent{event: "token_expired", data: "{}"}, nextStreamEvent(t, events, true))
	require.WithinDuration(t, renew, time.Now(), 300*time.Millisecond, "token_expired comes when the credential is due")

	f.steer(func() (time.Time, error) { return time.Time{}, streamSignedOut{"revoked"} })
	events = f.open(body, f.catchUp(body).Pos)
	require.Equal(t, "sync", nextStreamEvent(t, events, true).event)
	f.wakes <- true
	require.Equal(t, streamTestEvent{event: "signed_out", data: `{"reason":"revoked"}`}, nextStreamEvent(t, events, true))

	f.steer(func() (time.Time, error) { return time.Time{}, nil })
	events = f.open(body, f.catchUp(body).Pos)
	require.Equal(t, "sync", nextStreamEvent(t, events, true).event)
	f.deliveries.edit(t, key, func(*expiringDelivery) bool { return false }) // swept
	f.wakes <- true
	require.Equal(t, streamTestEvent{event: "reset", data: `{"reason":"expired"}`}, nextStreamEvent(t, events, true))

	events = f.open(body, f.catchUp(body).Pos)
	require.Equal(t, "sync", nextStreamEvent(t, events, true).event)
	f.deliveries.edit(t, key, func(record *expiringDelivery) bool { record.Stream = uuid.New(); return true })
	f.wakes <- true
	closedWithoutEvent(t, events)
}

// A live change (#22) replaces the stream's stored subscriptions and wakes it: the next batch carries a newly subscribed
// room, and an unsubscribe alone is a batch that saves the room's drop from the record. A connection that no stream holds
// answers 404, also once its stream has ended.
func TestSyncStreamTakesALiveChange(t *testing.T) {
	forum, content := uuid.New(), uuid.New()
	f := newStreamFixture(t, app.ConversationSyncRoom{ID: forum}, app.ConversationSyncRoom{ID: content})
	body := fmt.Sprintf(`{"conn_id":"tab","room_subscriptions":{%q:{"required_state":[["*","*"]]}}}`, f.ids.Room(forum))
	first := f.catchUp(body)
	require.NotContains(t, first.Rooms, f.ids.Room(content))
	events := f.open(body, first.Pos)
	require.Equal(t, "sync", nextStreamEvent(t, events, true).event)

	change := fmt.Sprintf(`{"room_subscriptions":{%q:{"required_state":[["*","*"]]}}}`, f.ids.Room(content))
	require.NoError(t, f.call(http.MethodPut, syncStreamPath+"/tab", change, http.StatusOK).Body.Close())
	f.wakes <- true // the change's wake
	subscribed := nextStreamEvent(t, events, true)
	require.Contains(t, subscribed.data, f.ids.Room(content), "the subscribed room's state comes on the open stream")

	unsubscribe := fmt.Sprintf(`{"unsubscribe_rooms":[%q]}`, f.ids.Room(forum))
	require.NoError(t, f.call(http.MethodPut, syncStreamPath+"/tab", unsubscribe, http.StatusOK).Body.Close())
	f.wakes <- true
	require.Equal(t, "sync", nextStreamEvent(t, events, true).event, "an unsubscribe alone is a batch")
	f.deliveries.mu.Lock()
	var record expiringDelivery
	require.NoError(t, json.Unmarshal(f.deliveries.rows[f.connection("tab")], &record))
	f.deliveries.mu.Unlock()
	held := make([]uuid.UUID, 0, len(record.Rooms))
	for _, room := range record.Rooms {
		held = append(held, room.ID)
	}
	require.Equal(t, []uuid.UUID{content}, held, "the record no longer holds the unsubscribed room")
	require.NotContains(t, string(record.Selection), f.ids.Room(forum))

	missing := f.call(http.MethodPut, syncStreamPath+"/other", change, http.StatusNotFound)
	var refused slidingTestReply
	require.NoError(t, json.NewDecoder(missing.Body).Decode(&refused))
	require.NoError(t, missing.Body.Close())
	require.Equal(t, "M_NOT_FOUND", refused.ErrCode, "a connection without a stream is unknown")

	// A stream whose client leaves gives its connection up, so a change for it is unknown too.
	leaving := `{"conn_id":"leaving"}`
	ctx, leave := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		f.server.URL+"/_matrix/client"+syncStreamPath+"?pos="+url.QueryEscape(f.catchUp(leaving).Pos), strings.NewReader(leaving))
	require.NoError(t, err)
	response, err := f.server.Client().Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, "sync", nextStreamEvent(t, streamTestEvents(t, response), true).event)
	leave()
	require.Eventually(t, func() bool {
		put, err := http.NewRequestWithContext(t.Context(), http.MethodPut, f.server.URL+"/_matrix/client"+syncStreamPath+"/leaving",
			strings.NewReader(change))
		require.NoError(t, err)
		answer, err := f.server.Client().Do(put)
		require.NoError(t, err)
		require.NoError(t, answer.Body.Close())
		return answer.StatusCode == http.StatusNotFound
	}, 3*time.Second, 20*time.Millisecond, "the connection is released once its stream ends")
}
