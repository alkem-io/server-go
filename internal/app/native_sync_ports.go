package app

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/kind"
)

// MatrixDeliveryRefreshInterval is the cadence for expiry refresh and sweep.
const MatrixDeliveryRefreshInterval = time.Minute

// MatrixDeliveryResume is how long after its last write a browser session's sync record can resume a sync.
const MatrixDeliveryResume = 7 * 24 * time.Hour

// SyncStateRecord is a committed account-data or receipt record.
type SyncStateRecord struct {
	ID           uuid.UUID
	ScopeID      uuid.UUID
	Kind         string
	Channel      string
	State        string // the kind's declared state rule (wire_type, tick, receipt, …)
	WireType     string
	SenderID     *uuid.UUID
	OwnerActorID *uuid.UUID
	StateKey     *string
	RelationID   *uuid.UUID
	Payload      json.RawMessage
	CreatedAt    time.Time
}

// NativeSyncRepository reads private account data within the request snapshot.
type NativeSyncRepository interface {
	AccountData(ctx context.Context, actor, scope uuid.UUID, wireType string) (SyncStateRecord, bool, error)
}

// SyncProfile is the face of an actor the viewer may see (erasure applied). Wire addresses come from the one ID
// codec, never from a profile.
type SyncProfile struct {
	DisplayName     string
	AvatarLocatorID *uuid.UUID
}

// SyncRoomFacts is what a read gathered about its rooms for the renderer: M5's memberships, the faces of their
// members and each room's anonymous READ verdict.
type SyncRoomFacts struct {
	Members       map[uuid.UUID]RoomMembership
	Profiles      map[uuid.UUID]SyncProfile
	WorldReadable map[uuid.UUID]bool
	CallStates    map[uuid.UUID][]SyncStateEvent
	Presence      []MatrixPresence
	Joined        map[uuid.UUID][]uuid.UUID // the joined members of each direct or group room the viewer has joined
}

// PresencePeers lists, in ID order, the viewer and everyone it shares one of the joined rooms with.
func (f *SyncRoomFacts) PresencePeers(viewer uuid.UUID) []uuid.UUID {
	peers := []uuid.UUID{viewer}
	if f != nil {
		for _, joined := range f.Joined {
			peers = append(peers, joined...)
		}
	}
	slices.SortFunc(peers, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(peers)
}

// SyncStateRenderer renders the complete current state of joined rooms for one wire protocol: M6's computed state
// (the one computed-state renderer), the access presentation from the anonymous READ verdict, and M5's powers and
// members. A room absent from the result has no current state for the actor and is narrowed out. Cleared is the
// explicit "no longer set" content of an event type.
type SyncStateRenderer interface {
	RoomStates(ctx context.Context, actor uuid.UUID, rooms []uuid.UUID, facts SyncRoomFacts) (map[uuid.UUID][]SyncStateEvent, error)
	// MembershipState is the part of a room's state M5 decides: its powers and selected members, as RoomStates renders
	// them; the emit recheck re-renders it alone under a fresher roster verdict.
	MembershipState(m RoomMembership, profiles map[uuid.UUID]SyncProfile) ([]SyncStateEvent, error)
	Cleared(eventType string) json.RawMessage
}

// NativeSyncProfiles resolves member/sender profiles for a viewer; package 08 owns member profiles and media.
type NativeSyncProfiles interface {
	Profiles(ctx context.Context, viewer uuid.UUID, actors []uuid.UUID) (map[uuid.UUID]SyncProfile, error)
}

// SyncTyping is the one shared ephemeral typing store (CS §5). The typing route writes it after actor equality and
// the send verdict; sync delivers it to viewers with current READ. It is never durable, replayed or a message.
type SyncTyping interface {
	// Typists lists each room's current typists in a stable order, each once while any of their devices types (expiry
	// after now), and the earliest expiry among those devices, zero when nobody is typing: a waiting sync wakes then.
	Typists(ctx context.Context, rooms []uuid.UUID, now time.Time) (map[uuid.UUID][]uuid.UUID, time.Time, error)
}

// SyncReaders hold the repositories bound to the request’s repeatable-read snapshot.
type SyncReaders struct {
	Stream     NativeSyncRepository
	Projection NativeProjectionRepository
	Messages   NativeMessageReadRepository
	Membership NativeMembershipRepository
	Profiles   NativeSyncProfiles
	Renderer   SyncStateRenderer
}

// SyncSnapshots runs fn over readers bound to one read-only repeatable-read snapshot, released when fn returns: no
// snapshot outlives a pull, and none is held across a long-poll wait.
type SyncSnapshots interface {
	Snapshot(ctx context.Context, fn func(context.Context, SyncReaders) error) error
}

// ConversationSnapshot names the database and recovery timeline of an MVCC snapshot.
type ConversationSnapshot struct {
	SystemIdentifier int64
	Timeline         int64
	Snapshot         string
}

func (s ConversationSnapshot) SameCluster(previous *ConversationSnapshot) bool {
	return previous != nil && s.SystemIdentifier == previous.SystemIdentifier && s.Timeline == previous.Timeline
}

type ConversationSyncRead struct {
	SnapshotOnly bool
	OmitPosition bool // /messages emits a room cursor. A supplied sync position still needs cluster validation.
	RoomTags     bool
	Markers      bool
	Unread       bool
	ThreadUnread bool
	Roster       bool
	Lazy         bool
	Since        *ConversationSnapshot
	Preferences  bool
	PresenceWait time.Duration
	Room         *uuid.UUID
	// ConversationRooms scopes the read to the reader's conversations plus these rooms; an empty slice reads the
	// conversations alone. A read without Room or ConversationRooms is refused: none projects the whole platform (#330).
	ConversationRooms []uuid.UUID
	Before            *int64
	After             *int64 // Explicit forward history boundary for Room.
	Limit             int
	// DeliveredMembers has every room the device was served, with the members delivered in it.
	DeliveredMembers map[uuid.UUID][]uuid.UUID
	// DeliveredPeers has the joined members each served direct or group room had when it was last read.
	DeliveredPeers map[uuid.UUID][]uuid.UUID
	// SelectRooms receives the current authorized list before timelines are read
	// and selects only this request's windows and explicit subscriptions.
	SelectRooms func([]ConversationSyncRoom) map[uuid.UUID]ConversationSyncWindow
	WatchRooms  func([]ConversationSyncRoom)
	// KeepDelivered reads, of the rooms DeliveredMembers lists, only those with a row or a change mark Since does not
	// show, besides the rooms not served yet and the named ones; it keeps the others as delivered (Reread, #325). It
	// applies to a read scoped by ConversationRooms alone; any other read is a full one, refused when it names no scope.
	// A sliding read (SelectRooms) may keep every direct and group room, held ones included, and reads a kept room
	// again when a window selects it without Keep (#22).
	KeepDelivered bool
}

type ConversationSyncWindow struct {
	Limit      int
	Fresh      bool
	FullRoster bool
	Keep       bool // the connection holds the room as this window renders it, so a kept room needs no read (#22)
}

func (r ConversationSyncRead) TimelineLimit() int {
	if r.Room != nil {
		return min(r.Limit, maxRoomHistoryPage)
	}
	return min(r.Limit, maxTimelineWindow)
}

type ConversationSyncRoom struct {
	DirectPeer     uuid.UUID
	ID             uuid.UUID
	State          RoomComputedState
	IsConversation bool
	ViewerName     string
	Heroes         []ConversationHero
	Others         int64
	Activity       int64
	Tags           map[string]bool
	TagData        json.RawMessage
	Push           kind.PushRoom   // the reader's mute and room rule, from their tags of the room (#375)
	MarkedUnread   json.RawMessage // the reader's m.marked_unread content, nil when never set
	Unread         *ConversationUnread
	UnreadThreads  map[uuid.UUID]ConversationUnread
	NumLive        int
	Timeline       []MessageRecord
	Markers        []SyncStateRecord
	Limited        bool
}

// MatrixPushRules is a reader's push rules as stored: their account rules and the level of each room that has one (#375).
type MatrixPushRules struct {
	Settings kind.PushSettings
	Rooms    map[uuid.UUID]kind.PushRoom
}

type ConversationUnread struct {
	Notifications int64 `json:"notification_count"`
	Highlights    int64 `json:"highlight_count"`
}

type ConversationHero struct {
	ActorID     uuid.UUID `json:"actor_id"`
	DisplayName string    `json:"display_name"`
}

type MatrixPresence struct {
	Actor      uuid.UUID
	Mode       string
	Status     string
	LastActive time.Time
}

type ConversationSyncPage struct {
	Next        ConversationSnapshot
	Preferences map[string]json.RawMessage
	// PushRules is the reader's push rules as stored, for a read of every tagged room; nil otherwise.
	PushRules *MatrixPushRules
	// PushSettings is the reader's account push rules, read with any room tags, which the unread counts follow (#375).
	PushSettings kind.PushSettings
	Rooms        []ConversationSyncRoom
	RoomFacts    *SyncRoomFacts
	Left         []MessageRecord
	Typing       map[uuid.UUID]json.RawMessage
	// Reread lists the rooms a KeepDelivered read read again; nil after a full read. Rooms holds those first, with
	// their room data, then the kept ones, with only their identity, direct peer, room account data and, for a
	// sliding read, their delivered activity.
	Reread map[uuid.UUID]bool
}

// ConversationThreadRead selects roots by their newest thread reply.
type ConversationThreadRead struct {
	Room         uuid.UUID
	Before       *int64
	Limit        int
	Participated bool
}

// MaxRelationDepth is the recursive Matrix relation depth used by the pinned clients.
const MaxRelationDepth = 3

// ConversationRelationRead selects the same-room descendants of one event.
type ConversationRelationRead struct {
	Room, Event uuid.UUID
	From        *int64
	Limit       int
	Depth       int32
	Forward     bool
	Kinds       []string
}

type ConversationEventPage struct {
	Events []MessageRecord
	Next   int64
}

func (r ConversationThreadRead) TimelineLimit() int   { return min(r.Limit, maxTimelineWindow) }
func (r ConversationRelationRead) TimelineLimit() int { return min(r.Limit, maxTimelineWindow) }
