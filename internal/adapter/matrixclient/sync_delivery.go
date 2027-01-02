package matrixclient

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

type matrixDeliveryStore interface {
	ReadMatrixDelivery(context.Context, uuid.UUID) ([]byte, time.Time, error)
	SaveMatrixDelivery(ctx context.Context, key, replaces uuid.UUID, previous, value []byte) (bool, error)
	// WakeActorSyncs wakes every waiting sync and stream of the actor, on every Core, once committed (#22).
	WakeActorSyncs(ctx context.Context, actor uuid.UUID) error
	// ReleaseMatrixDeliveryStream removes an ended stream's claim from its connection's record, if it still holds it.
	ReleaseMatrixDeliveryStream(ctx context.Context, key, stream uuid.UUID) error
}

// connectionNamespace keys the record of a sliding connection that names itself (#22).
var connectionNamespace = uuid.MustParse("5c1e0c52-7a57-4d0c-9d3e-1f6a3b2c4e71")

// connectionKey is the one record key of a device's sliding connection: every start, stream and live change of it
// meets there.
func connectionKey(device, conn string) uuid.UUID {
	return uuid.NewSHA1(connectionNamespace, []byte(device+"\x00"+conn))
}

// classicRoomMetadataKey is an internal delivery key, never a Matrix event type.
const classicRoomMetadataKey = "native.classic_room_metadata"

type deliveredStateKey struct {
	Type     string `json:"type"`
	StateKey string `json:"state_key"`
}

type deliveredKey struct {
	deliveredStateKey
	Hash string `json:"hash"`
}

type deliveredRoom struct {
	ID            uuid.UUID      `json:"id"`
	Keys          []deliveredKey `json:"keys"`
	TimelineDepth int            `json:"timeline_depth,omitempty"`
	// Peers are a direct or group room's joined members when it was read: its presence peers while it is kept (#325).
	Peers []uuid.UUID `json:"peers,omitempty"`
	// Config is the digest of the config a sliding room was rendered with: whether a window may keep it (#22).
	Config string `json:"config,omitempty"`
}

// syncConnection is the client's opaque Sliding Sync connection label.
type syncConnection string

type deliveredConnection struct {
	Protocol string          `json:"protocol"`
	Device   string          `json:"device"`
	ConnID   syncConnection  `json:"client_conn_id"`
	Rooms    []deliveredRoom `json:"rooms"`
	// Epoch is minted by each fresh start of a connection with a fixed record, so no earlier position matches it (#22).
	Epoch uuid.UUID `json:"epoch,omitzero"`
}

type expiringDelivery struct {
	deliveredConnection
	ExpiresAtUnix int64            `json:"expires_at_unix,omitempty"`
	PreviousRooms *[]deliveredRoom `json:"previous_rooms,omitempty"`
	Presence      string           `json:"presence,omitempty"`
	// Stream is the generation of the stream serving the connection, and Selection the lists and room subscriptions it
	// reads, which a live change replaces (#22). Neither is part of a position.
	Stream    uuid.UUID       `json:"stream,omitzero"`
	Selection json.RawMessage `json:"selection,omitempty"`
}

type syncDelivery struct {
	store     matrixDeliveryStore
	id        uuid.UUID
	replaces  uuid.UUID // the record a stale position named, removed when this one is created (#411)
	previous  []byte
	value     []byte
	old       map[uuid.UUID][]deliveredKey
	rooms     map[uuid.UUID]deliveredRoom
	peers     map[uuid.UUID][]uuid.UUID
	next      deliveredConnection
	oldHash   string
	oldExpiry int64
	refreshAt time.Time
	skipSave  bool
	resumed   bool // the position matched the record: a continuing read

	presence, oldPresence   string
	stream, oldStream       uuid.UUID
	selection, oldSelection json.RawMessage

	baselineRooms *[]deliveredRoom
	previousRooms *[]deliveredRoom
}

func startSyncDelivery(ctx context.Context, store matrixDeliveryStore, position conversationCursor, device, protocol string, connID syncConnection) (*syncDelivery, error) {
	d := &syncDelivery{store: store, next: deliveredConnection{
		Protocol: protocol, Device: device, ConnID: connID, Rooms: []deliveredRoom{},
	}}
	key, fixed := position.Delivery, protocol == slidingPosition && connID != ""
	if fixed {
		// A sliding connection that names itself keeps one record, whatever its position: two starts of it meet there (#22).
		key = connectionKey(device, string(connID))
	}
	if key != uuid.Nil {
		raw, refreshAt, err := store.ReadMatrixDelivery(ctx, key)
		if err != nil {
			return nil, err
		}
		if raw != nil {
			var old expiringDelivery
			if err := json.Unmarshal(raw, &old); err != nil {
				return nil, fmt.Errorf("decode Matrix delivery state: %w", err)
			}
			if fixed { // a fresh start replaces the record where it is
				d.id, d.previous, d.refreshAt = key, raw, refreshAt
			}
			d.oldPresence, d.oldStream, d.oldSelection = old.Presence, old.Stream, canonicalSelection(old.Selection)
			if old.Protocol == protocol && old.Device == device && old.ConnID == connID {
				if position.Delivery == key && d.resume(key, raw, refreshAt, position, old) {
					return d, nil
				}
				if !fixed {
					d.replaces = key
				}
			}
		}
	}
	if fixed {
		d.id, d.next.Epoch = key, uuid.New()
		return d, nil
	}
	fresh, err := uuid.NewRandom()
	d.id = fresh
	return d, err
}

// resume continues from the record when the position names what it holds.
func (d *syncDelivery) resume(key uuid.UUID, raw []byte, refreshAt time.Time, position conversationCursor, old expiringDelivery) bool {
	latest, _ := json.Marshal(old.deliveredConnection) // the fixed delivery fields always encode
	latestHash := deliveryHash(latest)
	matchedHash := latestHash
	if old.Protocol == slidingPosition && matchedHash != position.DeliveryHash && old.PreviousRooms != nil {
		old.Rooms = *old.PreviousRooms
		prior, _ := json.Marshal(old.deliveredConnection)
		matchedHash = deliveryHash(prior)
	}
	if matchedHash != position.DeliveryHash {
		return false
	}
	d.id, d.previous, d.resumed = key, raw, true
	d.oldHash, d.oldExpiry, d.refreshAt = latestHash, old.ExpiresAtUnix, refreshAt
	d.next.Epoch = old.Epoch
	if old.Protocol == slidingPosition {
		d.baselineRooms, d.previousRooms = &old.Rooms, old.PreviousRooms
	}
	d.old = make(map[uuid.UUID][]deliveredKey, len(old.Rooms))
	d.rooms = make(map[uuid.UUID]deliveredRoom, len(old.Rooms))
	d.peers = make(map[uuid.UUID][]uuid.UUID, len(old.Rooms))
	for _, room := range old.Rooms {
		d.old[room.ID], d.rooms[room.ID], d.peers[room.ID] = room.Keys, room, room.Peers
	}
	return true
}

func (d *syncDelivery) deliveredMembers(ids MatrixIDs) map[uuid.UUID][]uuid.UUID {
	out := make(map[uuid.UUID][]uuid.UUID, len(d.old))
	for room, keys := range d.old {
		var members []uuid.UUID // every served room is listed: its leave is read from it
		for _, key := range keys {
			if key.Type == "m.room.member" {
				if actor, err := ids.ParseUser(key.StateKey); err == nil {
					members = append(members, actor)
				}
			}
		}
		out[room] = members
	}
	return out
}

func (d *syncDelivery) changes(room uuid.UUID, current []app.SyncStateEvent, refresh bool) []app.SyncStateEvent {
	return d.selectedChanges(room, current, refresh, 0, func(app.SyncStateEvent) bool { return true })
}

// Compare authoritative current values before applying this poll's state filter.
// A key simply omitted by the client retains its last delivered hash.
func (d *syncDelivery) selectedChanges(room uuid.UUID, current []app.SyncStateEvent, refresh bool, depth int,
	selected func(app.SyncStateEvent) bool,
) []app.SyncStateEvent {
	prior := make(map[deliveredStateKey]string, len(d.old[room]))
	next := make(map[deliveredStateKey]string, len(current))
	for _, key := range d.old[room] {
		prior[key.deliveredStateKey] = key.Hash
		if key.Type == "m.room.member" {
			// Lazy membership omits actors until their state or timeline changes.
			next[key.deliveredStateKey] = key.Hash
		}
	}
	changes := make([]app.SyncStateEvent, 0, len(current))
	for _, ev := range current {
		key := deliveredStateKey{Type: ev.Type, StateKey: ev.StateKey}
		if !selected(ev) {
			if delivered, ok := prior[key]; ok {
				next[key] = delivered
			}
			continue
		}
		sum := sha256.Sum256(ev.Content)
		hash := hex.EncodeToString(sum[:])
		next[key] = hash
		if refresh || prior[key] != hash {
			changes = append(changes, ev)
		}
		if ev.Type == "m.room.member" && bytes.Equal(ev.Content, []byte(`{"membership":"leave"}`)) {
			delete(next, key)
		}
	}
	clears := make([]app.SyncStateEvent, 0)
	for _, key := range d.old[room] {
		if _, present := next[key.deliveredStateKey]; !present && clearComputedDeliveryKey(key.Type) {
			clears = append(clears, app.SyncStateEvent{Type: key.Type, StateKey: key.StateKey, Content: (ComputedStateEvents{}).Cleared(key.Type)})
		}
	}
	keys := make([]deliveredKey, 0, len(next))
	for key, hash := range next {
		keys = append(keys, deliveredKey{deliveredStateKey: key, Hash: hash})
	}
	slices.SortFunc(keys, func(a, b deliveredKey) int {
		if order := strings.Compare(a.Type, b.Type); order != 0 {
			return order
		}
		return strings.Compare(a.StateKey, b.StateKey)
	})
	d.next.Rooms = append(d.next.Rooms, deliveredRoom{ID: room, Keys: keys, TimelineDepth: depth})
	return append(clears, changes...)
}

// carry keeps the delivered state of a room this response did not read again, but for its current typists, which it
// returns when they differ from those delivered.
func (d *syncDelivery) carry(room uuid.UUID, typing json.RawMessage) json.RawMessage {
	keys := slices.Clone(d.old[room])
	sum := sha256.Sum256(typing)
	key := deliveredKey{deliveredStateKey{Type: typingEventType}, hex.EncodeToString(sum[:])}
	i := slices.IndexFunc(keys, func(k deliveredKey) bool { return k.Type == typingEventType })
	switch {
	case typing == nil || i >= 0 && keys[i] == key:
		typing = nil
	case i >= 0:
		keys[i] = key
	default:
		keys = append(keys, key)
		slices.SortFunc(keys, func(a, b deliveredKey) int {
			return cmp.Or(strings.Compare(a.Type, b.Type), strings.Compare(a.StateKey, b.StateKey))
		})
	}
	kept := d.rooms[room]
	kept.ID, kept.Keys = room, keys
	d.next.Rooms = append(d.next.Rooms, kept)
	return typing
}

// readPeers records the joined members a room read for this response has, for the reads that keep it.
func (d *syncDelivery) readPeers(room uuid.UUID, peers []uuid.UUID) {
	if d != nil && len(d.next.Rooms) > 0 && d.next.Rooms[len(d.next.Rooms)-1].ID == room {
		d.next.Rooms[len(d.next.Rooms)-1].Peers = peers
	}
}

func clearComputedDeliveryKey(typ string) bool {
	switch typ {
	case "m.room.name", "m.room.topic", "m.room.avatar", "m.space.parent", "m.space.child", "io.alkemio.room_context":
		return true
	default:
		return false
	}
}

func (d *syncDelivery) lostRooms() []uuid.UUID {
	lost := make(map[uuid.UUID]bool, len(d.old))
	for id := range d.old {
		lost[id] = true
	}
	for _, room := range d.next.Rooms {
		delete(lost, room.ID)
	}
	out := make([]uuid.UUID, 0, len(lost))
	for id := range lost {
		out = append(out, id)
	}
	return out
}

func (d *syncDelivery) hasRoomChange(rooms []app.ConversationSyncRoom) bool {
	if len(d.old) != len(rooms) {
		return true
	}
	for _, room := range rooms {
		if _, delivered := d.old[room.ID]; !delivered {
			return true
		}
	}
	return false
}

func (d *syncDelivery) seal(ctx context.Context, tokens *SyncTokens, typ string, position conversationCursor) (string, error) {
	if d != nil {
		slices.SortFunc(d.next.Rooms, func(a, b deliveredRoom) int { return bytes.Compare(a.ID[:], b.ID[:]) })
		for _, room := range d.next.Rooms { // a roster lists its peers in map order; one state must hash one way (#22)
			slices.SortFunc(room.Peers, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		}
		raw, err := json.Marshal(d.next)
		if err != nil {
			return "", err
		}
		// Extending retention must not invalidate a cursor for unchanged state.
		position.Delivery, position.DeliveryHash = d.id, deliveryHash(raw)
		// A browser session's record resumes for app.MatrixDeliveryResume after its last write, never past the
		// session's fixed end: the only expiry it stores, so a refresh of unchanged state writes just the timestamp (#410).
		var expiry int64
		if session, ok := app.SessionResolutionFrom(ctx); ok {
			expiry = session.AbsoluteExpiresAt.Unix()
		}
		unchanged := d.oldHash == position.DeliveryHash
		same := expiry == d.oldExpiry && d.presence == d.oldPresence && d.stream == d.oldStream && bytes.Equal(d.selection, d.oldSelection)
		d.skipSave = unchanged && same && time.Now().Before(d.refreshAt)
		d.value = nil
		if !d.skipSave && (!unchanged || !same) {
			d.value = d.deliveryValue(raw, expiry, unchanged)
		}
	}
	return tokens.seal(typ, position)
}

func (d *syncDelivery) deliveryValue(raw []byte, expiry int64, unchanged bool) []byte {
	previous := d.previousRooms
	if !unchanged {
		// The client sent this position, so it can resume here if the new response is lost.
		previous = d.baselineRooms
	}
	if expiry == 0 && previous == nil && d.presence == "" && d.stream == uuid.Nil {
		return raw
	}
	raw, _ = json.Marshal(expiringDelivery{deliveredConnection: d.next, ExpiresAtUnix: expiry, PreviousRooms: previous, Presence: d.presence,
		Stream: d.stream, Selection: d.selection})
	return raw
}

func deliveryHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return b64.EncodeToString(sum[:])
}

func (d *syncDelivery) save(ctx context.Context) error {
	if d.skipSave {
		return nil
	}
	ok, err := d.store.SaveMatrixDelivery(ctx, d.id, d.replaces, d.previous, d.value)
	if err != nil {
		return err
	}
	if !ok {
		return &Error{Status: http.StatusConflict, Code: "M_UNKNOWN", Message: "sync request superseded"}
	}
	return nil
}
