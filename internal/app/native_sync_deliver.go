package app

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// SyncStateEvent is a room state event in wire form. Ref identifies the actor or room behind the key.
type SyncStateEvent struct {
	Type     string
	StateKey string
	Ref      uuid.UUID
	Content  json.RawMessage
	EventID  uuid.UUID
	At       time.Time
}
