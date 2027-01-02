package app

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type OutboxMessage struct {
	ID            int64
	Redelivery    int16
	Kind          string
	AggregateID   uuid.UUID
	CorrelationID *uuid.UUID
	TraceParent   string // W3C traceparent of the span that enqueued the event; empty for background work
	Payload       json.RawMessage
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

const NativeMessageTextChangedKind = "chat.message.text.changed.v1"

type ReconcileTarget struct {
	ID      uuid.UUID
	Subtree bool
	Message bool
}

type OutboxPublisher interface {
	Publish(context.Context, OutboxMessage) error
}
type RelayStore interface {
	PublishBatch(context.Context, int32, func(context.Context, OutboxMessage) error) (int, error)
}

type RelayService struct {
	Store     RelayStore
	Publisher OutboxPublisher
}

// relayPage is how many pending rows one read takes; Run reads page after page until the backlog is published.
const relayPage = 100

// Run publishes every pending row: it reads pages until one comes back short, so a burst is not held to one page per
// tick.
func (r *RelayService) Run(ctx context.Context) (int, error) {
	published := 0
	for {
		n, err := r.Store.PublishBatch(ctx, relayPage, r.Publisher.Publish)
		published += n
		if err != nil || n < relayPage {
			return published, err
		}
	}
}

type ConsumerHandler interface {
	Handle(context.Context, OutboxMessage) error
}

// RetainedSourceHandler checks the delivery generation while loading its source in the handler transaction.
type RetainedSourceHandler interface {
	ConsumerHandler
	ChecksRetainedSource()
}

var (
	ErrOutboxSourceMissing = errors.New("retained outbox source missing")
	ErrOutboxSourceRead    = errors.New("retained outbox source read failed")
	ErrOutboxAttemptStale  = errors.New("stale outbox redelivery")
	ErrOutboxAttemptFuture = errors.New("future outbox redelivery")
)

type CommandReceiptHandler interface {
	AppliedReceipt(context.Context, OutboxMessage) (bool, error)
}
type DeadLetter struct {
	Capability string
	Message    OutboxMessage
	Subject    string
	Stream     string
	Sequence   uint64
	Error      string
}
type DeadLetterStore interface {
	CurrentOutboxAttempts(context.Context, []int64) (map[int64]int16, error)
	DeadLetter(context.Context, DeadLetter) error
}

func ValidOutboxKind(kind string) bool {
	if kind == "" {
		return false
	}
	for _, part := range strings.Split(kind, ".") {
		if part == "" {
			return false
		}
		for _, r := range part {
			if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789_-", r) {
				return false
			}
		}
	}
	last := kind[strings.LastIndex(kind, ".")+1:]
	if len(last) < 2 || last[0] != 'v' {
		return false
	}
	version, err := strconv.ParseUint(last[1:], 10, 32)
	return err == nil && version > 0 && strconv.FormatUint(version, 10) == last[1:]
}
