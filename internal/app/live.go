package app

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
)

// LiveEvents carries subscriptions' events: relayed outbox facts and loss-tolerant signals (P3); a lost signal costs one push.
type LiveEvents interface {
	Signal(topic string, key uuid.UUID, body json.RawMessage)
	FollowSignal(ctx context.Context, topic string, key uuid.UUID) (<-chan json.RawMessage, error)
	FollowFact(ctx context.Context, kind string, aggregate uuid.UUID) (<-chan json.RawMessage, error)
}

// LiveCreated is keyed by each ancestor of a created post (or of an activity's scope) and tells it what appeared Depth
// levels below it; LiveInbox is keyed by the inbox's recipient.
const LiveCreated, LiveInbox = "created", "inbox"

type LiveCreation struct {
	ID    uuid.UUID `json:"id"`
	Kind  string    `json:"kind"`
	Depth int       `json:"depth"`
}
