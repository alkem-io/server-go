package resolver

import (
	"context"

	"github.com/google/uuid"
)

func (r *mutationResolver) SendContactMessage(ctx context.Context, actor uuid.UUID, message string, onBehalfOf *uuid.UUID) (bool, error) {
	if err := mounted(r.Svc.ContactMessage); err != nil {
		return false, err
	}
	if err := r.Svc.ContactMessage.Send(ctx, actor, message, onBehalfOf); err != nil {
		return false, err
	}
	return true, nil
}
