package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrInvalidCollabToken = errors.New("invalid collab token")

type CollabClaims struct {
	Document          uuid.UUID     `json:"document"`
	Requester         uuid.UUID     `json:"requester"`
	Effective         uuid.UUID     `json:"effective"`
	Operation         FileOperation `json:"operation"`
	OperationResource uuid.UUID     `json:"operation_resource"`
	Role              string        `json:"role"`
	Room              CollabRoom    `json:"room"`
	ExpiresAt         int64         `json:"exp"`
}

// CollabRoom is the room-mode claim: single or multi-user, from the space's multi-user
// entitlement, with the reason when single; collab-service enforces one editor and reports the reason.
type CollabRoom struct {
	Mode   string `json:"mode"`
	Reason string `json:"reason,omitempty"`
}

type CollabTokenSigner interface {
	SignCollab(context.Context, CollabClaims, time.Time) (string, error)
}

type CollabTokenVerifier interface {
	VerifyCollab(context.Context, string, time.Time) (CollabClaims, error)
}
