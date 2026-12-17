package app

import "github.com/google/uuid"

// SyncWake is what a wake may have changed, in rising order: a pending wake keeps the widest one.
type SyncWake uint8

const (
	WakeTyping SyncWake = iota + 1 // a room's typists; the snapshot stands
	WakeRooms                      // rows in rooms of the last read (the actor's own private rows too), or presence
	WakeAccess                     // an access or unkeyed hint: grants, new rooms; read everything again
)

// StreamWakes routes stream and typing hints to an actor and the rooms of its current sync read.
type StreamWakes interface {
	SubscribeActor(actor uuid.UUID) (wake <-chan SyncWake, watch func([]ConversationSyncRoom), cancel func())
}
