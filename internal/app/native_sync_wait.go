package app

import "github.com/google/uuid"

// StreamWakes routes stream and typing hints to an actor and the rooms of its current sync read. A wake carries
// true when the stream changed and false when only a room's typists did. Hinted returns, and clears, the rooms the
// stream hints since its last call named; all reports a hint that named none (the actor itself, a broadcast, or one
// before the first watch), which asks for a full read.
type StreamWakes interface {
	SubscribeActor(actor uuid.UUID) (wake <-chan bool, watch func([]ConversationSyncRoom),
		hinted func() (rooms map[uuid.UUID]bool, all bool), cancel func())
}
