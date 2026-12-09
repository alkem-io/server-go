package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type NativeCommentsService struct {
	Repository NativeCurrentMessageReadRepository
}

func (s *NativeCommentsService) ReadCurrentMessages(ctx context.Context, refs []NativeMessageRef) (map[NativeMessageRef]CurrentMessage, error) {
	actor := ActorFrom(ctx)
	if actor.Requester == uuid.Nil || actor.Effective == uuid.Nil {
		return nil, domain.ErrForbidden
	}
	return s.Repository.ReadCurrentMessages(ctx, refs)
}
