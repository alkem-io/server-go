package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

func (s *IdentityCaptureService) Bootstrap(ctx context.Context) error {
	if err := s.validateCapture(); err != nil {
		return err
	}
	installed, err := s.captureGeneration(ctx)
	if err != nil {
		return err
	}
	return s.bootstrap(ctx, installed)
}

func (s *IdentityCaptureService) validateCapture() error {
	if s.Source == nil || s.Repository == nil || s.Identities == nil || s.Logger == nil {
		return fmt.Errorf("identity capture composition: %w", domain.ErrInvalid)
	}
	return nil
}

func (s *IdentityCaptureService) captureGeneration(ctx context.Context) (time.Time, error) {
	installed, err := s.Source.Check(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if installed.IsZero() {
		return time.Time{}, fmt.Errorf("identity capture generation is absent: %w", domain.ErrInvalid)
	}
	return installed, nil
}

func (s *IdentityCaptureService) bootstrap(ctx context.Context, installed time.Time) error {
	completed, err := s.Repository.IdentityCaptureBootstrap(ctx)
	if err != nil {
		return err
	}
	if completed != nil && !installed.After(*completed) {
		return nil
	}
	keys, err := s.providerKeys(ctx)
	if err != nil {
		return err
	}
	bindings, err := s.Repository.IdentityCaptureBindings(ctx)
	if err != nil {
		return err
	}
	known := retainedCaptureBindings(bindings)
	if len(keys) == 0 && len(known) > 0 {
		return fmt.Errorf("empty provider listing with retained bindings: %w", domain.ErrUnavailable)
	}
	for id := range known {
		keys[id] = struct{}{}
	}
	ids := make([]uuid.UUID, 0, len(keys))
	for id := range keys {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	for _, id := range ids {
		binding, exists := known[id]
		if !exists {
			if err := s.provisionUnbound(ctx, id, false); err != nil {
				return err
			}
			continue
		}
		if err := s.projectKnownIdentity(ctx, binding, nil); err != nil {
			return err
		}
	}
	return s.completeBootstrap(ctx, installed)
}

func (s *IdentityCaptureService) completeBootstrap(ctx context.Context, installed time.Time) error {
	observed, err := s.Source.Check(ctx)
	if err != nil {
		return err
	}
	if !observed.Equal(installed) {
		return fmt.Errorf("identity capture generation changed during bootstrap: %w", domain.ErrConflict)
	}
	return s.Repository.CompleteIdentityCaptureBootstrap(ctx, installed, observed, s.Registration.CoreServiceActor)
}

func retainedCaptureBindings(bindings []IdentityCaptureBinding) map[uuid.UUID]IdentityCaptureBinding {
	known := make(map[uuid.UUID]IdentityCaptureBinding, len(bindings))
	for _, binding := range bindings {
		if binding.State == "deleted" {
			continue
		}
		known[binding.IdentityID] = binding
	}
	return known
}

func (s *IdentityCaptureService) providerKeys(ctx context.Context) (map[uuid.UUID]struct{}, error) {
	keys, seen := make(map[uuid.UUID]struct{}), make(map[string]bool)
	for token := ""; ; {
		if seen[token] {
			return nil, fmt.Errorf("identity provider listing repeats a page: %w", domain.ErrInvalid)
		}
		seen[token] = true
		page, err := s.Identities.Identities(ctx, token)
		if err != nil {
			return nil, err
		}
		for _, id := range page.IDs {
			keys[id] = struct{}{}
		}
		if page.Next == "" {
			return keys, nil
		}
		token = page.Next
	}
}

func (s *IdentityCaptureService) projectKnownIdentity(ctx context.Context, binding IdentityCaptureBinding, hint *IdentityCaptureHint) error {
	return s.Repository.WithIdentityCaptureWrite(ctx, binding.IdentityID, func(ctx context.Context, tx IdentityCaptureTx) error {
		current, err := checkedCaptureBinding(ctx, tx, binding)
		if err != nil || current.State == "deleted" {
			return err
		}
		observed, err := s.readCapturedIdentity(ctx, tx, current)
		if err != nil || observed == nil {
			return err
		}
		if hint != nil && observed.State == "active" && current.ParkedMode == string(ParkKept) {
			return ErrActorRestoreUnavailable
		}
		if hint != nil && observed.State == "inactive" && current.ParkedMode == "" {
			return tx.ApplyCapturedLifecycle(ctx, *hint, observed.State, s.Registration.CoreServiceActor)
		}
		if current.ParkedMode != "" {
			return nil
		}
		return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return observed, nil }, hint == nil)
	})
}

func checkedCaptureBinding(ctx context.Context, tx IdentityCaptureTx, binding IdentityCaptureBinding) (IdentityCaptureBinding, error) {
	current, err := tx.CaptureBinding(ctx)
	if err != nil {
		return IdentityCaptureBinding{}, err
	}
	if current.ActorID != binding.ActorID || current.IdentityID != binding.IdentityID {
		return IdentityCaptureBinding{}, fmt.Errorf("identity capture binding changed: %w", domain.ErrInvalid)
	}
	return current, nil
}

func (s *IdentityCaptureService) readCapturedIdentity(ctx context.Context, tx IdentityCaptureTx, binding IdentityCaptureBinding) (*identity.Identity, error) {
	observed, err := s.Identities.Identity(ctx, binding.IdentityID)
	if errors.Is(err, domain.ErrNotFound) {
		if binding.State == "bound" {
			if err := tx.ReconcileIdentityBinding(ctx, false, s.Registration.CoreServiceActor); err != nil {
				return nil, err
			}
			s.Logger.Error("identity authority is unconfirmed", zap.String("actorID", binding.ActorID.String()))
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if observed == nil || (observed.State != "active" && observed.State != "inactive") {
		return nil, domain.ErrInvalid
	}
	if binding.ParkedMode == "" && binding.State == "unconfirmed" {
		if err := tx.ReconcileIdentityBinding(ctx, true, s.Registration.CoreServiceActor); err != nil {
			return nil, err
		}
	}
	return observed, nil
}
