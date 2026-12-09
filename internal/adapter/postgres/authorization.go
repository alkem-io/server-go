package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/app"
)

var _ app.BoundAuthorization = (*BoundStore)(nil)

func (s *BoundStore) EvaluateAuthorization(ctx context.Context, demands []app.AuthorizationDemand, proofs bool) ([]app.AuthorizationDecision, error) {
	if s == nil || s.db == nil {
		return nil, app.ErrActorUnbound
	}
	result, err := s.db.EvaluateAuthorization(ctx, demands, proofs)
	return result, mapErr(err)
}
