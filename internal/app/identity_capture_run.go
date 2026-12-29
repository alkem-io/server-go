package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func (s *IdentityCaptureService) Run(ctx context.Context, pollInterval time.Duration) error {
	if err := s.validateCapture(); err != nil {
		return err
	}
	if pollInterval <= 0 {
		return fmt.Errorf("identity capture poll composition: %w", domain.ErrInvalid)
	}
	var bootstrapped time.Time
	for {
		generation, err := s.captureGeneration(ctx)
		if err != nil {
			return logging.Diagnostic("identity capture poll readiness").Wrap(err)
		}
		if !bootstrapped.Equal(generation) {
			if err := s.bootstrap(ctx, generation); err != nil {
				return logging.Diagnostic("identity capture bootstrap").Wrap(err)
			}
			bootstrapped = generation
		}
		hint, err := s.Source.Next(ctx)
		if err != nil {
			return logging.Diagnostic("identity capture read hint").Wrap(err)
		}
		if hint != nil && s.projectCapturedHint(ctx, *hint) {
			continue
		}
		wake, cancel := context.WithTimeout(ctx, pollInterval)
		err = s.Source.Wait(wake)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return logging.Diagnostic("identity capture wait").Wrap(err)
		}
	}
}

func (s *IdentityCaptureService) projectCapturedHint(ctx context.Context, hint IdentityCaptureHint) bool {
	fields := []zap.Field{zap.Int64("hintID", hint.ID), zap.String("identityID", hint.IdentityID.String())}
	if err := s.projectHint(ctx, hint, false); err != nil {
		if !errors.Is(err, ErrActorRestoreUnavailable) {
			s.Logger.Warn("identity capture projection failed", append(fields, zap.Error(err))...)
			return false
		}
		s.Logger.Info("identity capture refused restoration", append(fields, zap.Error(err))...)
	}
	if _, err := s.Source.Ack(ctx, hint.IdentityID, hint.BatchIDs); err != nil {
		s.Logger.Warn("identity capture acknowledgement failed", append(fields, zap.Error(err))...)
		return false
	}
	return true
}

// CaptureIdentity is one projection attempt for a signed-in identity, committed before it returns: no capture
// loop and no provisioning retry. An insert lost to a concurrent capture returns nil; the caller reads the winner.
func (s *IdentityCaptureService) CaptureIdentity(ctx context.Context, id uuid.UUID) error {
	if s.Repository == nil || s.Identities == nil || s.Logger == nil || id == uuid.Nil {
		return fmt.Errorf("identity capture composition: %w", domain.ErrInvalid)
	}
	err := s.projectHint(ctx, IdentityCaptureHint{IdentityID: id}, true)
	if errors.Is(err, ErrIdentityProvisionRetry) {
		return nil
	}
	return err
}

func (s *IdentityCaptureService) projectHint(ctx context.Context, hint IdentityCaptureHint, once bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	retire := hint.IdentityDeleted
	binding, err := s.Repository.IdentityCaptureBinding(ctx, hint.IdentityID)
	if errors.Is(err, domain.ErrNotFound) {
		if retire {
			return nil
		}
		return s.provisionUnbound(ctx, hint.IdentityID, once)
	}
	if err != nil || binding.State == "deleted" {
		return err
	}
	if retire {
		return s.Repository.WithIdentityCaptureWrite(ctx, hint.IdentityID, func(ctx context.Context, tx IdentityCaptureTx) error {
			current, err := checkedCaptureBinding(ctx, tx, binding)
			if err != nil || current.State == "deleted" {
				return err
			}
			return tx.RetireIdentityBinding(ctx)
		})
	}
	return s.projectKnownIdentity(ctx, binding, &hint)
}

func (s *IdentityCaptureService) provisionUnbound(ctx context.Context, id uuid.UUID, once bool) error {
	provision := s.Registration.Provision
	if once {
		provision = s.Registration.ProvisionOnce
	}
	err := provision(ctx, id)
	var reason string
	switch {
	case errors.Is(err, ErrIdentityProvisionConflict):
		reason = "permanent_provisioning_conflict"
	case errors.Is(err, errInvalidRegistrationTraits):
		reason = "invalid_registration_traits"
	default:
		return err
	}
	s.Logger.Error("identity capture cannot provision unbound identity", zap.String("identityID", id.String()),
		zap.String("reason", reason), zap.Error(err),
		zap.Uint64("identity_capture_provision_refusals_total", s.provisionRefusals.Add(1)))
	return nil
}
