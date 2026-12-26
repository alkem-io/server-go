package matrixclient

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// A classic long poll whose timer fires with no wake since its read answers from that read (C4): the idle poll costs
// one read, not two.
func TestClassicSyncTimeoutAnswersFromTheLastRead(t *testing.T) {
	ctx, _ := platformEntryContext()
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	reader := &classicPreferencePage{page: app.ConversationSyncPage{
		Next: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}, Preferences: showOnline(true),
	}}
	wakes := make(slidingTestWake, 1)
	sync := &SyncRoutes{Tokens: tokens, MaxTimeout: time.Minute, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: MatrixIDs{Server: "fixture.test"}}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationStrictRoutes(reader, wakes)})
	first := serveWithin(t, router, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync", nil))
	since := nextBatch(t, first.Body.Bytes())

	reader.reads = 0
	idle := serveWithin(t, router, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?timeout=50&since="+url.QueryEscape(since), nil))
	require.Equal(t, 1, reader.reads, "the timer answers from the read that found nothing")
	require.NotEmpty(t, nextBatch(t, idle.Body.Bytes()))

	reader.reads = 0
	wakes <- true
	serveWithin(t, router, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?timeout=200&since="+url.QueryEscape(since), nil))
	require.Equal(t, 2, reader.reads, "a wake still reads again before the timer answers")

	// A wake that arrives while the read outlasts the timeout is pending when the wait starts, beside the fired timer.
	for range 20 {
		reader.reads = 0
		reader.afterRead = func() {
			time.Sleep(20 * time.Millisecond)
			wakes <- true
		}
		serveWithin(t, router, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?timeout=5&since="+url.QueryEscape(since), nil))
		require.Equal(t, 2, reader.reads, "a wake pending at the timeout reads once more")
	}
}

// The same for a Simplified Sliding Sync poll.
func TestSlidingSyncTimeoutAnswersFromTheLastRead(t *testing.T) {
	ctx, sess := platformEntryContext()
	room := uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reads := 0
	reader := &slidingReaderFixture{viewer: sess.ActorID, rooms: []app.ConversationSyncRoom{{ID: room}},
		page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	reader.afterRead = func() { reads++ }
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	wakes := make(slidingTestWake, 1)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(), MaxRequestBytes: 65536,
		MaxTimeout: time.Minute, Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: func(r chi.Router) { routes.Sliding(r, reader, wakes, nil) }})
	body := fmt.Sprintf(`{"room_subscriptions":{%q:{}}}`, ids.Room(room))
	post := func(query string) slidingTestReply {
		t.Helper()
		w := serveWithin(t, router, httptest.NewRequest(http.MethodPost, "/_matrix/client"+slidingSyncPath+query, strings.NewReader(body)))
		var response slidingTestReply
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
	pos := post("").Pos

	reads = 0
	idle := post("?timeout=50&pos=" + url.QueryEscape(pos))
	require.Equal(t, 1, reads, "the timer answers from the read that found nothing")
	require.NotEmpty(t, idle.Pos)

	reads = 0
	wakes <- true
	pos = post("?timeout=200&pos=" + url.QueryEscape(idle.Pos)).Pos
	require.Equal(t, 2, reads, "a wake still reads again before the timer answers")

	// A wake that arrives while the read outlasts the timeout is pending when the wait starts, beside the fired timer.
	for range 20 {
		reads = 0
		first := true
		reader.afterRead = func() {
			reads++
			if first {
				first = false
				time.Sleep(20 * time.Millisecond)
				wakes <- true
			}
		}
		pos = post("?timeout=5&pos=" + url.QueryEscape(pos)).Pos
		require.Equal(t, 2, reads, "a wake pending at the timeout reads once more")
	}
}

func nextBatch(t *testing.T, raw []byte) string {
	t.Helper()
	var body struct {
		Next string `json:"next_batch"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	return body.Next
}
