package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) SetOrganizationVerification(ctx context.Context, id uuid.UUID, event string) (*model.Organization, error) {
	if err := mounted(r.Svc.OrganizationVerification); err != nil {
		return nil, err
	}
	if err := r.Svc.OrganizationVerification.Apply(ctx, id, event); err != nil {
		return nil, err
	}
	node, err := r.rereadNode(ctx, id)
	if err != nil {
		return nil, err
	}
	organization, ok := node.(*model.Organization)
	if !ok {
		return nil, domain.ErrNotFound
	}
	return organization, nil
}
