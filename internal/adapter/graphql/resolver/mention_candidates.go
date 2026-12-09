package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func (r *queryResolver) MentionCandidates(ctx context.Context, room uuid.UUID, prefix string, first int, after *string) (*model.ActorConnection, error) {
	page, err := r.Svc.ActorDirectory.MentionCandidates(ctx, room, prefix, first, after, actorPageSelection(ctx, "edges", "node"))
	if err != nil {
		return nil, err
	}
	return actorDirectoryConnection(page), nil
}
