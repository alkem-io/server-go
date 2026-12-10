package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/logging"
)

func (s *IdentityCaptureService) ObserveSecondFactor(ctx context.Context, providerID, trigger uuid.UUID, method string, at time.Time) error {
	switch method {
	case "totp", "webauthn", "lookup_secret":
	default:
		return domain.ErrInvalid
	}
	if providerID == uuid.Nil || trigger == uuid.Nil {
		return domain.ErrInvalid
	}
	bound := false
	err := s.Repository.WithIdentityCaptureWrite(ctx, providerID, func(ctx context.Context, tx IdentityCaptureTx) error {
		bound = true
		binding, err := tx.CaptureBinding(ctx)
		if err != nil {
			return err
		}
		if binding.State != "bound" || binding.EntityType != "user" {
			logging.Logger(ctx).Warn("Kratos factor change ignored without a live user binding")
			return nil
		}
		payload, _ := json.Marshal(struct {
			Method string `json:"method"`
		}{method})
		const factKind = "identity.second_factor_changed.v1"
		entry := &audit.Write{
			ID: uuid.NewSHA1(trigger, []byte(factKind)), Category: audit.CategoryAuthentication,
			Action: "second_factor_changed", Outcome: audit.OutcomeCompleted, InitiatorRole: audit.InitiatorSelf,
			SubjectID: &binding.ActorID, CorrelationID: &trigger, Payload: payload,
		}
		event, err := identityProjectionFact(IdentityProjection{ActorID: binding.ActorID}, factKind, at, nil)
		if err != nil {
			return err
		}
		return tx.RecordIdentityObservation(ctx, entry, event)
	})
	if !bound && errors.Is(err, domain.ErrNotFound) {
		logging.Logger(ctx).Warn("Kratos factor change ignored without a live user binding")
		return nil
	}
	return err
}
