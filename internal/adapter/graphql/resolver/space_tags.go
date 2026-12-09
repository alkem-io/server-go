package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) SpaceTags(ctx context.Context, space uuid.UUID, stage *uuid.UUID) ([]model.TagCount, error) {
	if r.Svc.SpaceTags == nil {
		return nil, domain.ErrUnavailable
	}
	tags, err := r.Svc.SpaceTags.ReadSpaceTags(ctx, space, stage)
	if err != nil {
		return nil, err
	}
	result := make([]model.TagCount, 0, len(tags))
	for _, tag := range tags {
		result = append(result, model.TagCount{Tag: tag.Tag, Count: tag.Count})
	}
	return result, nil
}
