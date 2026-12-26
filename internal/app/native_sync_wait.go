package app

import "github.com/google/uuid"

// StreamWakes routes stream and typing hints to an actor and the rooms of its current sync read. A wake carries
// true when the stream changed and false when only a room's typists did.
type StreamWakes interface {
	SubscribeActor(actor uuid.UUID) (wake <-chan bool, watch func([]ConversationSyncRoom), cancel func())
}
