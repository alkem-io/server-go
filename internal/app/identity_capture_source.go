package app

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// IdentityCaptureHint is the oldest notice; BatchIDs are the notices for its identity visible in the same read.
// IdentityDeleted records whether any notice in that batch reports a durable identity deletion. SecondFactors are the
// batch's second-factor changes, one per Kratos transaction, in the order Kratos made them.
type IdentityCaptureHint struct {
	ID              int64
	IdentityID      uuid.UUID
	Source          string
	Op              string
	ChangedAt       time.Time
	BatchIDs        []int64
	IdentityDeleted bool
	SecondFactors   []SecondFactorTransition
}

// SecondFactorTransition is what one Kratos transaction did to the identity's second factors, read from its notices:
// the "<type>:<time set up>" stamps its credential rows held before and after (sorted), when it ran, and its last notice.
type SecondFactorTransition struct {
	Before, After []string
	At            time.Time
	Last          int64
}

type IdentityCaptureSource interface {
	Check(context.Context) (time.Time, error)
	Next(context.Context) (*IdentityCaptureHint, error)
	Ack(context.Context, uuid.UUID, []int64) (int64, error)
	Wait(context.Context) error
}
