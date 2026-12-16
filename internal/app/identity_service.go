package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type identityLookups interface {
	LinkedActor(context.Context, uuid.UUID) (LinkedIdentity, error)
}

// LinkedIdentity is a Kratos identity's linked actor and its projected address, read in one statement.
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
	linked, err := s.Projection(ctx, authenticationID)
	return linked.Actor, err
}

// Projection is Linked with the actor's projected address, from the same statement.
func (s *LinkedIdentityService) Projection(ctx context.Context, authenticationID uuid.UUID) (LinkedIdentity, error) {
	linked, err := s.lookups.LinkedActor(ctx, authenticationID)
	if err != nil {
		return LinkedIdentity{}, fmt.Errorf("linked %s: %w", authenticationID, err)
	}
	return linked, nil
}
