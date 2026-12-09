package app

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// IdentityCaptureHint is the oldest notice; BatchIDs are the notices for its identity visible in the same read.
// IdentityDeleted records whether any notice in that batch reports a durable identity deletion.
type IdentityCaptureHint struct {
	ID              int64
	IdentityID      uuid.UUID
	Source          string
	Op              string
	ChangedAt       time.Time
	BatchIDs        []int64
	IdentityDeleted bool
}

type IdentityCaptureSource interface {
	Check(context.Context) (time.Time, error)
	Next(context.Context) (*IdentityCaptureHint, error)
	Ack(context.Context, uuid.UUID, []int64) (int64, error)
	Wait(context.Context) error
}
