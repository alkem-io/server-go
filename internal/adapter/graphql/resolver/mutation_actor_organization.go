package resolver

import (
	"context"
	"encoding/json"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func (r *mutationResolver) CreateOrganization(ctx context.Context, blueprint any, handle *string) (*model.BlueprintResult, error) {
	// The GraphQL JSON scalar yields only JSON values.
	encoded, _ := json.Marshal(blueprint)
	result, err := r.Svc.SpaceCreate.CreateOrganizationIntent(ctx, encoded, handle)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}
