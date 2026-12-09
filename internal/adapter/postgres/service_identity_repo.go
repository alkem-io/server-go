package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) ServiceActor(ctx context.Context, handle string) (uuid.UUID, error) {
	var ids []uuid.UUID
	var err error
	if s.view != nil {
		ids, err = s.BindView(s.view).q.ServiceActor(ctx, handle)
	} else {
		ids, err = unboundQueries(s.source).ServiceActor(ctx, handle)
	}
	if err != nil {
		return uuid.Nil, mapErr(err)
	}
	if len(ids) != 1 {
		return uuid.Nil, fmt.Errorf("service actor %q requires exactly one declared active binding: %w", handle, domain.ErrInvalid)
	}
	return ids[0], nil
}
