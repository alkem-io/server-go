package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type ConversationResetService struct {
	Repository interface {
		ResetConversation(context.Context, uuid.UUID) error
	}
}

func (s *ConversationResetService) Reset(ctx context.Context, room uuid.UUID) error {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Effective == uuid.Nil || actor.Requester == uuid.Nil {
		return domain.ErrForbidden
	}
	if room == uuid.Nil {
		return domain.ErrInvalid
	}
	return s.Repository.ResetConversation(ctx, room)
}
