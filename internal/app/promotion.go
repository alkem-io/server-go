package app

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type PromotionTx interface {
	Credentials() credential.Repository
	Audit() audit.Repository
	SetPromoteFact(context.Context, uuid.UUID, bool) error
}

type PromotionService struct {
	Write func(context.Context, func(context.Context, PromotionTx) error) error
}

func (s *PromotionService) Set(ctx context.Context, id uuid.UUID, promote bool) error {
	return s.Write(ctx, func(ctx context.Context, tx PromotionTx) error {
		allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, credential.PrivilegePlatformPromoteManage())
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		if err := tx.SetPromoteFact(ctx, id, promote); err != nil {
			return err
		}
		payload, _ := json.Marshal(struct {
			Promote bool `json:"promote"`
		}{Promote: promote})
		// Record every successful request, including an explicit re-application of the same value.
		return tx.Audit().Append(ctx, &audit.Write{
			Category: "platform_resource", Action: "promote_changed", SubjectID: &id,
			InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted, Payload: payload,
		})
	})
}
