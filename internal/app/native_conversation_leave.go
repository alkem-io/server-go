package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type NativeConversationLeaveRepository interface {
	LeaveNativeConversation(context.Context, uuid.UUID) error
}

type NativeConversationLeaveService struct {
	Repository NativeConversationLeaveRepository
}

func (s *NativeConversationLeaveService) Leave(ctx context.Context, room uuid.UUID) error {
	actor := ActorFrom(ctx)
	identity, bound := MessageIdentityFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil ||
		!bound || identity.Transport != MessageTransportMatrix {
		return domain.ErrForbidden
	}
	if room == uuid.Nil {
		return domain.ErrInvalid
	}
	return s.Repository.LeaveNativeConversation(ctx, room)
}
