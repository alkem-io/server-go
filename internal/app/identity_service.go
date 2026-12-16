package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type identityLookups interface {
	LinkedActor(context.Context, uuid.UUID) (uuid.UUID, error)
}

// LinkedIdentity is a Kratos identity's linked actor and its projected address, read with the actor's admission.
type LinkedIdentity struct {
	Actor         uuid.UUID
	Email         string
	EmailVerified bool
}

type LinkedIdentityService struct {
	lookups identityLookups
}

func NewLinkedIdentityService(lookups identityLookups) *LinkedIdentityService {
	return &LinkedIdentityService{lookups: lookups}
}

// Linked resolves a Kratos identity to its already-linked actor, read-only: never links or provisions.
func (s *LinkedIdentityService) Linked(ctx context.Context, authenticationID uuid.UUID) (uuid.UUID, error) {
	actor, err := s.lookups.LinkedActor(ctx, authenticationID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("linked %s: %w", authenticationID, err)
	}
	return actor, nil
}
