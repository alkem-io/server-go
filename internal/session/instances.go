package session

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type InstanceAdmission uint8

const (
	InstanceAdmitted InstanceAdmission = iota + 1
	InstanceAtLimit
)

type InstanceStore interface {
	AdmitInstance(ctx context.Context, sid string, instance uuid.UUID, maxDevices int, idleWindow time.Duration) (InstanceAdmission, error)
	ReleaseInstance(ctx context.Context, sid string, instance uuid.UUID) error
}
