package app

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

type TransferAdmission struct {
	Source                         uuid.UUID
	ResourceType                   string
	Offer, Accept, Capacity, Audit bool
}

func (s *SpaceWriteService) Transfer(ctx context.Context, id, target uuid.UUID) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.SpaceWrites()
		admission, err := repo.TransferAdmission(ctx, id, target)
		if err != nil {
			return err
		}
		if admission.Source == uuid.Nil {
			return domain.ErrInvalid
		}
		if !admission.Offer || !admission.Accept {
			return domain.ErrForbidden
		}
		if admission.Source == target {
			return nil
		}
		if !admission.Capacity {
			return domain.ErrEntitlement
		}
		if admission.ResourceType == "space" {
			err = setSpaceHost(ctx, tx, id, &admission.Source, target)
		} else {
			err = repo.TransferParent(ctx, id, admission.Source, target)
		}
		if err != nil || !admission.Audit {
			return err
		}
		payload, _ := json.Marshal(struct {
			ResourceKind string    `json:"resourceKind"`
			FromAccount  uuid.UUID `json:"fromAccountId"`
			ToAccount    uuid.UUID `json:"toAccountId"`
		}{admission.ResourceType, admission.Source, target})
		return tx.Audit().Append(ctx, &audit.Write{
			Category: "platform_resource", Action: "resource_moved", SubjectID: &id,
			InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted, Payload: payload,
		})
	})
}
