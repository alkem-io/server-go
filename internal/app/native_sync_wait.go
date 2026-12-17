package app

import "github.com/google/uuid"

// SyncWakes is a source of notifications that prompt a fresh sync read.
type SyncWakes interface {
	Subscribe() (wake <-chan struct{}, cancel func())
}

// StreamWakes routes durable stream hints to an actor and the rooms of its current sync read.
type StreamWakes interface {
	SubscribeActor(actor uuid.UUID) (wake <-chan struct{}, watch func([]ConversationSyncRoom), cancel func())
}
