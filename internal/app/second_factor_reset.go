package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/identity"
)

type SecondFactorResetService struct {
	Repository             IdentityProjectionRepository
	RevokeProviderSessions func(context.Context, uuid.UUID) error
	Provider               interface {
		RemoveSecondFactors(context.Context, uuid.UUID) ([]identity.SecondFactorCredential, error)
		ReplaceResetPassword(context.Context, uuid.UUID) (bool, *time.Time, error)
		RevokeResetSessions(context.Context, uuid.UUID) (int, error)
	}
}

type SecondFactorResetResult struct {
	RemovedCredentialTypes []identity.SecondFactorCredential `json:"removedCredentialTypes"`
	PasswordInvalidated    bool                              `json:"passwordInvalidated"`
	SessionsRevoked        *int                              `json:"sessionsRevoked,omitempty"`
}

type secondFactorReset struct {
	SecondFactorResetResult
	IdentityID      uuid.UUID  `json:"kratosIdentityId"`
	PasswordChanged *time.Time `json:"passwordLastChangedAt,omitempty"`
	FailedStep      string     `json:"failedStep,omitempty"`
	FailureReason   string     `json:"failure_reason,omitempty"`
}

var secondFactorResetOwners = []string{"support", "users-admin"}

func (s *SecondFactorResetService) Reset(ctx context.Context, subject uuid.UUID, invalidatePassword bool) (SecondFactorResetResult, error) {
	outcome := secondFactorReset{SecondFactorResetResult: SecondFactorResetResult{RemovedCredentialTypes: []identity.SecondFactorCredential{}}}
	intent := audit.Write{Category: audit.CategoryAuthentication, Action: "second_factor_reset_started",
		SubjectID: &subject}
	err := s.Repository.WithIdentityWrite(ctx, subject, func(ctx context.Context, tx IdentityProjectionTx) error {
		actor := ActorFrom(ctx)
		allowed, err := tx.Credentials().HasPrivilege(ctx, actor.Effective, entity.PlatformID, "PLATFORM_SECOND_FACTOR_RESET")
		if err != nil {
			return err
		}
		if !allowed || subject == actor.Requester || subject == actor.Effective {
			return domain.ErrForbidden
		}
		if intent.InitiatorRole, err = tx.Audit().AuthorisingRole(ctx, &subject, secondFactorResetOwners...); err != nil {
			return err
		}
		target, err := tx.IdentityProjection(ctx)
		if err != nil {
			return err
		}
		outcome.IdentityID = target.IdentityID
		intent.Payload, _ = json.Marshal(map[string]any{"kratosIdentityId": target.IdentityID, "invalidatePassword": invalidatePassword})
		return tx.Audit().BeginIntent(ctx, &intent)
	})
	if err != nil {
		return SecondFactorResetResult{}, err
	}
	step, err := s.applyProviderReset(ctx, &outcome, invalidatePassword)
	terminal := audit.Write{Category: intent.Category, SubjectID: intent.SubjectID, InitiatorRole: intent.InitiatorRole, CorrelationID: intent.CorrelationID}
	record := context.WithoutCancel(ctx)
	if err == nil {
		err = s.completeReset(record, &terminal, outcome)
		step = "application_sessions"
	}
	if err != nil {
		outcome.PasswordChanged = nil
		outcome.FailedStep, outcome.FailureReason = step, "unknown"
		var providerStatus interface{ HTTPStatus() int }
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			outcome.FailureReason = "timeout"
		case errors.As(err, &providerStatus):
			outcome.FailureReason = fmt.Sprintf("http_%d", providerStatus.HTTPStatus())
		}
		terminal.Action, terminal.Outcome = "second_factor_reset_failed", audit.OutcomeFailed
		terminal.Payload, _ = json.Marshal(outcome)
		auditErr := s.Repository.WithIdentityWrite(record, subject, func(ctx context.Context, tx IdentityProjectionTx) error {
			if step == "hydra_sessions" { // the Kratos reset is done, so earlier platform sign-ins end with it
				if err := endSignIns(ctx, tx, outcome.IdentityID); err != nil {
					return err
				}
			}
			return tx.Audit().Append(ctx, &terminal)
		})
		return SecondFactorResetResult{}, fmt.Errorf("support second-factor reset %s: %w", step, errors.Join(err, auditErr))
	}
	return outcome.SecondFactorResetResult, nil
}

func (s *SecondFactorResetService) applyProviderReset(ctx context.Context, outcome *secondFactorReset, invalidatePassword bool) (string, error) {
	factors := []identity.SecondFactorCredential{identity.SecondFactorTOTP, identity.SecondFactorWebAuthn, identity.SecondFactorRecovery}
	removed := make(map[identity.SecondFactorCredential]bool, len(factors))
	defer func() {
		outcome.RemovedCredentialTypes = slices.DeleteFunc(factors, func(factor identity.SecondFactorCredential) bool { return !removed[factor] })
	}()
	replacePassword := func(ctx context.Context) error {
		applied, changedAt, err := s.Provider.ReplaceResetPassword(ctx, outcome.IdentityID)
		outcome.PasswordInvalidated = outcome.PasswordInvalidated || applied
		outcome.PasswordChanged = changedAt
		return err
	}
	if invalidatePassword {
		if err := replacePassword(ctx); err != nil {
			return "kratos_password", err
		}
	}
	for pass := range 2 {
		applied, err := s.Provider.RemoveSecondFactors(ctx, outcome.IdentityID)
		if err != nil {
			return "kratos_credentials", err
		}
		for _, factor := range applied {
			removed[factor] = true
		}
		if pass == 0 {
			session, cancel := context.WithTimeout(ctx, 5*time.Second)
			revoked, err := s.Provider.RevokeResetSessions(session, outcome.IdentityID)
			cancel()
			if err != nil {
				return "kratos_sessions", err
			}
			outcome.SessionsRevoked = &revoked
		}
	}
	if invalidatePassword {
		if err := replacePassword(ctx); err != nil {
			return "kratos_password", err
		}
	}
	return "hydra_sessions", s.RevokeProviderSessions(ctx, outcome.IdentityID)
}

func (s *SecondFactorResetService) completeReset(ctx context.Context, terminal *audit.Write, outcome secondFactorReset) error {
	terminal.Action, terminal.Outcome = "second_factor_reset_completed", audit.OutcomeCompleted
	terminal.Payload, _ = json.Marshal(outcome)
	return s.Repository.WithIdentityWrite(ctx, *terminal.SubjectID, func(ctx context.Context, tx IdentityProjectionTx) error {
		done, err := tx.Audit().HasOutcome(ctx, terminal.Category, terminal.Action, *terminal.CorrelationID, terminal.Outcome)
		if err != nil || done {
			return err
		}
		if _, err := tx.CutoffPlatformSessions(ctx, outcome.IdentityID); err != nil {
			return err
		}
		// The person hears of the removed factors from the capture, which sees the reset's one Kratos change.
		return tx.Audit().Append(ctx, terminal)
	})
}

// endSignIns ends earlier platform sign-ins. No binding left (the account was parked meanwhile) leaves nothing to cut,
// and the failure is still audited.
func endSignIns(ctx context.Context, tx IdentityProjectionTx, identityID uuid.UUID) error {
	_, err := tx.CutoffPlatformSessions(ctx, identityID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}
