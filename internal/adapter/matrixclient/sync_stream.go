package matrixclient

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

const syncStreamPath = "/unstable/io.alkemio.sync_stream"

// syncStreamKeepAlive is the stream's keep-alive cadence, within the 20 to 25 s its clients expect (#22); tests shorten it.
var syncStreamKeepAlive = 20 * time.Second

var (
	// errStreamReplaced ends a stream whose connection another stream or a poll holds now: it closes without an event.
	errStreamReplaced = errors.New("sync stream replaced")
	// errStreamExpired ends a stream whose delivery record expired: it resets, and its client catches up afresh.
	errStreamExpired = errors.New("sync stream position expired")
	// errCredentialExpired ends a stream whose credential must be renewed: its client reconnects with a fresh one.
	errCredentialExpired = errors.New("sync stream credential expired")
)

// streamSignedOut ends a stream whose admission is refused, with the reason its client is told.
type streamSignedOut struct{ reason string }

func (e streamSignedOut) Error() string { return "sync stream signed out: " + e.reason }

// streamSelection is the part of a stream's request that a live change replaces, stored in its delivery record (#22).
type streamSelection struct {
	Lists             map[string]slidingList       `json:"lists"`
	RoomSubscriptions map[string]slidingRoomConfig `json:"room_subscriptions"`
}

// canonicalSelection is a stored selection as Go encodes it: PostgreSQL returns jsonb with its own key order and spacing,
// and the stream compares the bytes with its own.
func canonicalSelection(raw json.RawMessage) json.RawMessage {
	var selection streamSelection
	if raw == nil || json.Unmarshal(raw, &selection) != nil {
		return raw
	}
	canonical, _ := json.Marshal(selection) // plain values always encode
	return canonical
}

// streamCredential is what the gateway forwards to a stream: the platform session's handle, which its recheck resolves
// again, and when the credential must be renewed.
type streamCredential struct {
	handle string
	until  time.Time
}

type streamCredentialKey struct{}

// syncStream is one open stream: its response, its wake subscription and keep-alive, and what it keeps between steps.
type syncStream struct {
	w          http.ResponseWriter
	flush      *http.ResponseController
	wake       <-chan bool
	watch      func([]app.ConversationSyncRoom)
	ticker     *time.Ticker
	readmit    func(context.Context) (time.Time, error)
	generation uuid.UUID
	pos, mode  string
	stored     json.RawMessage // the selection the stream last read from its record
	lists      string          // the wire lists last sent
	until      time.Time       // when the credential must be renewed
	tickAt     time.Time       // when the next tick is due
	started    bool
	claimed    bool // a save wrote the stream's generation into the record
	changed    bool // the selection changed since the last batch
}

// stream serves a sliding connection as one server-sent-events response (#22). It is the read POST sliding sync runs,
// in the shared loop for the stream's life: it subscribes to its wakes before it first reads its record, its opening
// claims the record with the stream's generation, and every later step checks its admission and its record first.
func (s *slidingRoutes) stream(w http.ResponseWriter, r *http.Request) {
	sess, selection, mode, ok := s.parse(w, r)
	if !ok {
		return
	}
	if selection.request.ConnID == "" {
		WriteError(w, InvalidParam("a sync stream needs a conn_id"))
		return
	}
	stored, err := json.Marshal(streamSelection{selection.request.Lists, selection.request.RoomSubscriptions})
	if err != nil || s.Readmit == nil {
		s.fail(w, "sync stream", cmp.Or(err, errors.New("no readmission")))
		return
	}
	wake, watch, cancel := s.wakes.SubscribeActor(sess.ActorID)
	defer cancel()
	credential, _ := r.Context().Value(streamCredentialKey{}).(streamCredential)
	st := &syncStream{w: w, flush: http.NewResponseController(w), wake: wake, watch: watch, ticker: time.NewTicker(syncStreamKeepAlive),
		readmit:    func(ctx context.Context) (time.Time, error) { return s.Readmit(ctx, r, sess) },
		generation: uuid.New(), pos: cmp.Or(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("pos")), mode: mode,
		stored: stored, until: credential.until}
	defer st.ticker.Stop()
	selection.sticky = true
	p, err := s.prepare(r.Context(), sess, selection, mode, st.pos, st)
	if err == nil {
		err = s.pollSliding(r.Context(), sess, p, s.MaxTimeout, st)
	}
	switch {
	case st.started:
		s.endStream(r.Context(), st, err)
	case r.Context().Err() == nil:
		s.fail(w, "sync stream", err)
	}
	if st.claimed {
		// The opening's save claimed the connection, also when the stream then failed before it started. The request
		// has ended, so the release runs on without its cancellation; a later stream's or poll's claim stays.
		key := connectionKey(sess.DeviceID, string(selection.request.ConnID))
		if err := s.Deliveries.ReleaseMatrixDeliveryStream(context.WithoutCancel(r.Context()), key, st.generation); err != nil {
			s.Logger.Warn("sync stream release", zap.Error(err))
		}
	}
}

// adopt binds a stream's read to its record. The opening claims it with the stream's generation and selection; every
// later read finds them there, takes a selection a live change stored, or ends the stream. A poll's read (nil) claims
// the record for no stream, so a stream of its connection ends.
func (st *syncStream) adopt(d *syncDelivery, selection *slidingSelection, ids MatrixIDs) (*slidingSelection, error) {
	if st == nil {
		return selection, nil
	}
	d.stream, d.selection = st.generation, st.stored
	if !st.started {
		return selection, nil
	}
	switch {
	case d.previous == nil:
		return nil, errStreamExpired
	case d.oldStream != st.generation:
		return nil, errStreamReplaced
	}
	d.presence = d.oldPresence // a live change may have set it
	if bytes.Equal(d.oldSelection, st.stored) {
		return selection, nil // kept with the windows its last read chose
	}
	var stored streamSelection
	if err := json.Unmarshal(d.oldSelection, &stored); err != nil {
		return nil, err
	}
	wire := selection.request
	wire.Lists, wire.RoomSubscriptions = stored.Lists, stored.RoomSubscriptions
	next, err := wire.request(ids)
	if err != nil {
		return nil, err
	}
	next.sticky = true
	st.stored, st.changed, d.selection = d.oldSelection, true, d.oldSelection
	return next, nil
}

// watchOwnRooms points a stream's reads at its own subscription, where the reader names the rooms it reads; a poll
// (nil) subscribes when it first waits.
func (st *syncStream) watchOwnRooms(req *app.ConversationSyncRead) {
	if st == nil {
		return
	}
	req.WatchRooms = st.watch
	if req.SnapshotOnly {
		st.watch(nil)
	}
}

// recheck runs before every step of a stream after its opening, before any statement: the credential's clock and its
// admission, then its record at its position. It reports a changed selection, which the step must read afresh.
func (st *syncStream) recheck(ctx context.Context, s *slidingRoutes, sess Session, p *slidingPoll) (bool, error) {
	if !st.until.IsZero() && !time.Now().Before(st.until) {
		return false, errCredentialExpired
	}
	until, err := st.readmit(ctx)
	if err != nil {
		return false, err
	}
	if st.until = until; !until.IsZero() && !time.Now().Before(until) {
		return false, errCredentialExpired
	}
	next, err := s.prepare(ctx, sess, p.selection, st.mode, st.pos, st)
	if err != nil {
		return false, err
	}
	p.req, p.selection, p.delivery, p.prior = next.req, next.selection, next.delivery, next.prior
	return st.changed, nil
}

// deliver sends a step's batch when it has news: rooms or extensions, presence, changed list counts or windows, or a
// changed selection. The opening always answers, as a POST without a timeout does, so the client holds its position and
// lists; a tick refreshes the record. After a batch the step keeps only the baseline, so a typing-only wake sends none of
// it again.
func (st *syncStream) deliver(ctx context.Context, s *slidingRoutes, sess Session, p *slidingPoll, tick bool) error {
	lists, err := json.Marshal(s.wireLists(p.selection.windows))
	if err != nil {
		return err
	}
	news := !st.started || p.changed || st.changed || string(lists) != st.lists
	if !news && !tick {
		return nil
	}
	page, err := s.respond(ctx, sess, p.page, p.selection, p.delivery, p.prior, p.rooms, p.extensions)
	var conflict *Error
	if st.started && errors.As(err, &conflict) && conflict.Status == http.StatusConflict {
		return nil // a live change or another stream wrote the record first; its wake brings the next step
	}
	if err != nil {
		return err
	}
	st.claimed = true
	if err := st.open(ctx, s, sess, p.delivery.oldStream != uuid.Nil); err != nil {
		return err
	}
	news = news || p.extensions[presenceExtension] != nil
	st.pos, _ = page["pos"].(string)
	st.lists, st.changed = string(lists), false
	p.page.Reread = map[uuid.UUID]bool{}
	for i := range p.page.Rooms {
		p.page.Rooms[i].Markers = nil
	}
	if !news {
		return nil
	}
	return st.event("sync", st.pos, page)
}

// open starts the response once the opening has claimed the record. An opening that took the record from another
// stream wakes the actor's syncs, so that the older stream, on any Core, finds the record taken and closes. After a
// catch-up or a released stream the record names no stream, and the actor's other syncs need no step.
func (st *syncStream) open(ctx context.Context, s *slidingRoutes, sess Session, replaced bool) error {
	if st.started {
		return nil
	}
	if replaced {
		if err := s.Deliveries.WakeActorSyncs(ctx, sess.ActorID); err != nil {
			return err
		}
	}
	header := st.w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache, no-transform")
	header.Set("X-Accel-Buffering", "no")
	st.w.WriteHeader(http.StatusOK)
	st.started = true
	return st.flush.Flush()
}

// nextTick is the time to the stream's next tick, MATRIX_SYNC_MAX_WAIT after its last, or to the instant its credential
// must be renewed when that comes first.
func (st *syncStream) nextTick(ticked bool, longest time.Duration) time.Duration {
	if ticked || st.tickAt.IsZero() {
		st.tickAt = time.Now().Add(longest)
	}
	next := st.tickAt
	if !st.until.IsZero() && st.until.Before(next) {
		next = st.until
	}
	return max(time.Until(next), 0)
}

// keepAlive fires the stream's keep-alive; a POST or classic sync has none.
func (st *syncStream) keepAlive() <-chan time.Time {
	if st == nil {
		return nil
	}
	return st.ticker.C
}

func (st *syncStream) ping() error { return st.write(": ping\n\n") }

// event writes one event; a sync batch names its position as the event's ID, which a reconnect resumes from.
func (st *syncStream) event(name, pos string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if pos != "" {
		pos = "id: " + pos + "\n"
	}
	return st.write("event: " + name + "\n" + pos + "data: " + string(raw) + "\n\n")
}

func (st *syncStream) write(chunk string) error {
	if _, err := io.WriteString(st.w, chunk); err != nil {
		return err
	}
	return st.flush.Flush()
}

// endStream closes a started stream with the event its ending calls for. A replaced stream and a closed request send
// nothing; any other failure closes without an event, and the client reconnects.
func (s *slidingRoutes) endStream(ctx context.Context, st *syncStream, err error) {
	var refused *Error
	var signedOut streamSignedOut
	switch {
	case ctx.Err() != nil, errors.Is(err, errStreamReplaced):
	case errors.Is(err, otherClusterPosition):
		_ = st.event("reset", "", map[string]string{"reason": "cluster"})
	case errors.Is(err, errStreamExpired), errors.As(err, &refused) && refused.Code == "M_UNKNOWN_POS":
		_ = st.event("reset", "", map[string]string{"reason": "expired"})
	case errors.Is(err, errCredentialExpired):
		_ = st.event("token_expired", "", struct{}{})
	case errors.As(err, &signedOut):
		_ = st.event("signed_out", "", map[string]string{"reason": signedOut.reason})
	default:
		s.Logger.Error("sync stream", zap.Error(err))
	}
}

// liveChange is a live change's body: the stream's new lists, its new and dropped room subscriptions and its presence.
type liveChange struct {
	Lists             *map[string]slidingList      `json:"lists"`
	RoomSubscriptions map[string]slidingRoomConfig `json:"room_subscriptions"`
	Unsubscribe       []string                     `json:"unsubscribe_rooms"`
	SetPresence       *string                      `json:"set_presence"`
}

// change replaces an open stream's selection in its delivery record and wakes the stream on whichever Core holds it
// (#22). Any valid token of the device may send it. A connection without a stream is unknown; its client opens one.
func (s *slidingRoutes) change(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	raw, err := readSendBody(w, r, s.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var in *liveChange
	if err := json.Unmarshal(raw, &in); err != nil || in == nil {
		WriteError(w, BadJSON("invalid sync stream change"))
		return
	}
	presence, setPresence := "", in.SetPresence != nil || r.URL.Query().Has("set_presence")
	if presence, err = syncPresenceMode(r.URL.Query(), in.SetPresence); err != nil {
		WriteError(w, err)
		return
	}
	key := connectionKey(sess.DeviceID, chi.URLParam(r, "connID"))
	for landed := false; !landed; {
		record, _, err := s.Deliveries.ReadMatrixDelivery(r.Context(), key)
		var next []byte
		if err == nil {
			if next, err = in.apply(record, setPresence, presence, s.IDs); err == nil {
				// The stream's own saves are the only other writer; a lost compare-and-set reads the record again.
				landed, err = s.Deliveries.SaveMatrixDelivery(r.Context(), key, uuid.Nil, record, next)
			}
		}
		var refused *Error
		if errors.As(err, &refused) {
			WriteError(w, err)
			return
		}
		if err != nil {
			s.fail(w, "sync stream change", err)
			return
		}
	}
	if err := s.Deliveries.WakeActorSyncs(r.Context(), sess.ActorID); err != nil {
		s.fail(w, "sync stream change", err)
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

// apply is the record with the change's selection and presence, or M_NOT_FOUND when no stream holds the connection.
func (c *liveChange) apply(record []byte, setPresence bool, presence string, ids MatrixIDs) ([]byte, error) {
	var old expiringDelivery
	if record == nil || json.Unmarshal(record, &old) != nil || old.Stream == uuid.Nil {
		return nil, NotFound("unknown sync stream connection")
	}
	var selection streamSelection
	if err := json.Unmarshal(old.Selection, &selection); err != nil {
		return nil, err
	}
	if c.Lists != nil {
		selection.Lists = *c.Lists
	}
	if selection.RoomSubscriptions == nil {
		selection.RoomSubscriptions = map[string]slidingRoomConfig{}
	}
	maps.Copy(selection.RoomSubscriptions, c.RoomSubscriptions)
	for _, room := range c.Unsubscribe {
		delete(selection.RoomSubscriptions, room)
	}
	if _, err := (slidingRequest{Lists: selection.Lists, RoomSubscriptions: selection.RoomSubscriptions}).request(ids); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(selection)
	if err != nil {
		return nil, err
	}
	if old.Selection = raw; setPresence {
		old.Presence = presence
	}
	return json.Marshal(old)
}
