package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) ResetConversation(ctx context.Context, id uuid.UUID) (*model.Room, error) {
	if err := mounted(r.Svc.ConversationReset); err != nil {
		return nil, err
	}
	if err := r.Svc.ConversationReset.Reset(ctx, id); err != nil {
		return nil, err
	}
	node, err := (&queryResolver{Resolver: r.Resolver}).Node(ctx, id)
	if err != nil {
		return nil, err
	}
	room, ok := node.(*model.Room)
	if !ok {
		return nil, domain.ErrNotFound
	}
	return room, nil
}
