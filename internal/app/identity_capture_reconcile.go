package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// ReconcileUnconfirmed applies a confirmed operator decision to the binding
// shown in the preview. A provider outage leaves the retained slot unchanged.
func (s *IdentityCaptureService) ReconcileUnconfirmed(ctx context.Context, binding IdentityCaptureBinding) error {
	return s.Repository.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx IdentityCaptureTx) error {
		current, err := checkedCaptureBinding(ctx, tx, binding)
		if err != nil {
			return err
		}
		if current.State != "unconfirmed" {
			return fmt.Errorf("identity is no longer unconfirmed: %w", domain.ErrConflict)
		}
		observed, err := s.Identities.Identity(ctx, current.IdentityID)
		if errors.Is(err, domain.ErrNotFound) {
			return tx.RetireIdentityBinding(ctx)
		}
		if err != nil {
			return err
		}
		if observed == nil || observed.ID != current.IdentityID || (observed.State != "active" && observed.State != "inactive") {
			return fmt.Errorf("invalid provider identity observation: %w", domain.ErrInvalid)
		}
		return tx.ReconcileIdentityBinding(ctx, true, uuid.Nil)
	})
}
