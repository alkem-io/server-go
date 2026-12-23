package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type MessageTransport string

const (
	MessageTransportMatrix MessageTransport = "matrix"
	MessageTransportServer MessageTransport = "server"
)

// MessageAuthority identifies the verified device authority; zero is unbound.
type MessageAuthority uint8

const (
	MessageAuthorityBearer MessageAuthority = iota + 1
	MessageAuthorityPlatformSession
)

// MessageIdentity is supplied by the verified adapter, never by a client input.
// The actor remains the authenticated ActorContext.
type MessageIdentity struct {
	DeviceID       string
	ServiceActorID uuid.UUID
	Transport      MessageTransport
	Authority      MessageAuthority
	GrantRef       *DeviceGrantRef
}

type MessageAttachment struct {
	FileID    uuid.UUID
	LocatorID uuid.UUID
}

// MessageWrite contains a normalized intent. Registry-named handlers derive its
// sender, private owner, state key and relation columns from the verified actor
// and kind schema. QueueMessage does not commit.
type MessageWrite struct {
	RecordID    uuid.UUID
	ScopeID     uuid.UUID
	KindID      uuid.UUID
	Payload     json.RawMessage
	RelationID  *uuid.UUID
	Operation   string
	ClientTxnID string
	Attachments []MessageAttachment
}

type MessageWriteOutcome string

const (
	MessageInserted  MessageWriteOutcome = "inserted"
	MessageReplayed  MessageWriteOutcome = "replayed"
	MessageUnchanged MessageWriteOutcome = "unchanged"
)

// MessageWriteResult is an identity receipt, not permission to read content.
// RecordID is absent when an unchanged intent has no existing record, and for a read marker, which is keyed by its
// reader, room, kind and category rather than by a record of its own.
type MessageWriteResult struct {
	RecordID *uuid.UUID
	ScopeID  uuid.UUID
	Outcome  MessageWriteOutcome
}

type NativeMessageTransaction interface {
	QueueMessage(context.Context, MessageWrite) (MessageWriteResult, error)
}

type MessageReadMode string

const (
	MessageReadCurrent  MessageReadMode = "current"
	MessageReadTimeline MessageReadMode = "timeline"
)

// MessageReadQuery in current mode pages original message slots with selected content.
// Timeline mode pages every admitted timeline event, including relations and
// redactions. Both modes use the same fresh SQL read gate and snapshot.
type MessageReadQuery struct {
	ActorID     uuid.UUID
	ScopeID     uuid.UUID
	MessageID   *uuid.UUID
	Mode        MessageReadMode
	First       int
	Last        int
	After       string
	Before      string
	ReplyRootID *uuid.UUID
}

type MessageRecord struct {
	ID             uuid.UUID
	ScopeID        uuid.UUID
	KindID         uuid.UUID
	Kind           string
	SenderID       *uuid.UUID
	OwnerActorID   *uuid.UUID
	StateKey       *string
	RelationID     *uuid.UUID
	RelationKind   string
	ReplyRootID    *uuid.UUID
	Payload        json.RawMessage
	Media          *MessageFileView
	OriginServerTS time.Time
	Redacted       bool
	SenderErased   bool
	Thread         *MessageThreadSummary
	Annotations    []MessageReactionSummary
	// MemberFace is a join's member as the reader may see them now, read with the record; nil names nobody.
	MemberFace *SyncProfile
	// TransactionID is the client transaction ID of the reader's own write, set only when the reading device made it.
	TransactionID string
}

type MessageReactionSummary struct {
	Key      string
	Count    int
	ActorIDs []uuid.UUID
	Mine     bool
}

type MessageReaction struct {
	ID       uuid.UUID
	Key      string
	SenderID *uuid.UUID
	SentAt   time.Time
	Mine     bool
}

type MessageCapabilities struct {
	Edit   bool
	Delete bool
	React  bool
}

type RoomCapabilities struct {
	CreateMessage bool
	React         bool
	DeleteAny     bool
}

type MessageFileView struct {
	FileID          uuid.UUID
	LocatorID       uuid.UUID
	DisplayName     string
	Alt             string
	AspectRatio     *float64
	MimeType        string
	Size            int64
	ContentMetadata json.RawMessage
}

type MessageThreadSummary struct {
	Latest       *MessageRecord
	Count        int
	Participated bool
}

type MessageView struct {
	Original       MessageRecord
	CurrentPayload json.RawMessage
	Replacement    *MessageRecord
	Redacted       bool
	Capabilities   MessageCapabilities
	ReactionEvents []MessageReaction
	Reactions      []MessageReactionSummary
	Thread         *MessageThreadSummary
}

type MessageEdge struct {
	Cursor string
	Node   MessageView
}

type MessagePageInfo struct {
	HasNextPage     bool
	HasPreviousPage bool
	StartCursor     *string
	EndCursor       *string
}

type MessagePage struct {
	Edges      []MessageEdge
	PageInfo   MessagePageInfo
	TotalCount int
}

type NativeRoom struct {
	ID            uuid.UUID
	OwnerID       uuid.UUID
	Kind          string
	Subject       *string // nil when the room has no profile: no name, never an empty one
	Privileges    []string
	Capabilities  RoomCapabilities
	MessageCount  int
	LastMessageAt *time.Time
}

type MessageDocument struct {
	Room NativeRoom
	Page MessagePage
}

type MessageCountQuery struct {
	ActorID  uuid.UUID
	RoomIDs  []uuid.UUID
	OwnerIDs []uuid.UUID
}

type MessageCount struct {
	RoomID        uuid.UUID
	OwnerID       uuid.UUID
	Count         int
	LastMessageAt *time.Time
}

type NativeMessageReadRepository interface {
	ReadMessages(context.Context, MessageReadQuery) (MessageDocument, error)
	ReadRooms(context.Context, MessageCountQuery) ([]NativeRoom, error)
	MessageCounts(context.Context, MessageCountQuery) ([]MessageCount, error)
}

type NativeMessageRef struct {
	RoomID    uuid.UUID
	MessageID uuid.UUID
}

type CurrentMessage struct {
	Payload  json.RawMessage
	Redacted bool
}

type NativeCurrentMessageReadRepository interface {
	ReadCurrentMessages(context.Context, []NativeMessageRef) (map[NativeMessageRef]CurrentMessage, error)
}
