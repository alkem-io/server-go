package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

type IdentityProjection struct {
	ActorID                     uuid.UUID
	IdentityID                  uuid.UUID
	Email                       string
	EmailVerified               bool
	Terms                       bool
	PasswordCredentialUpdatedAt *time.Time
}

type identityProjectionWriter interface {
	IdentityProjection(context.Context) (IdentityProjection, error)
	UpdateIdentityProjection(context.Context, IdentityProjection) error
	Enqueue(context.Context, []kind.OutboxEvent) error
}

type IdentityProjectionTx interface {
	identityProjectionWriter
	Credentials() credential.Repository
	Audit() audit.Repository
	IdentityID(context.Context) (uuid.UUID, error)
	CutoffPlatformSessions(context.Context, uuid.UUID) (time.Time, error)
	UnfinishedEmailChange(context.Context) (*uuid.UUID, error)
}

type IdentityProjectionRepository interface {
	WithIdentityRead(context.Context, uuid.UUID, func(context.Context, IdentityProjectionTx) error) error
	WithIdentityWrite(context.Context, uuid.UUID, func(context.Context, IdentityProjectionTx) error) error
}

type IdentityProjector struct{}

func (IdentityProjector) ProjectLocked(ctx context.Context, tx identityProjectionWriter, read func(context.Context) (*identity.Identity, error), initial bool) error {
	current, err := tx.IdentityProjection(ctx)
	if err != nil {
		return fmt.Errorf("read identity projection: %w", err)
	}
	observed, err := read(ctx)
	if err != nil {
		return fmt.Errorf("read identity authority: %w", err)
	}
	if observed == nil || observed.Email == "" {
		return fmt.Errorf("identity authority mismatch: %w", domain.ErrInvalid)
	}
	next := current
	next.Email, next.EmailVerified = observed.Email, observed.EmailVerified
	if observed.Terms != nil {
		next.Terms = *observed.Terms
	}
	changed := next.Email != current.Email || next.EmailVerified != current.EmailVerified || next.Terms != current.Terms
	advanced := observed.PasswordCredentialUpdatedAt != nil && (current.PasswordCredentialUpdatedAt == nil || observed.PasswordCredentialUpdatedAt.After(*current.PasswordCredentialUpdatedAt))
	if advanced {
		next.PasswordCredentialUpdatedAt = observed.PasswordCredentialUpdatedAt
		changed = true
	}
	if !changed {
		return nil
	}
	events, err := identityProjectionFacts(current, next, observed, initial, advanced)
	if err != nil {
		return err
	}
	if err = tx.UpdateIdentityProjection(ctx, next); err != nil {
		return fmt.Errorf("update identity projection: %w", err)
	}
	return tx.Enqueue(ctx, events)
}

func identityProjectionFacts(current, next IdentityProjection, observed *identity.Identity, initial, advanced bool) ([]kind.OutboxEvent, error) {
	if initial {
		return nil, nil
	}
	events := make([]kind.OutboxEvent, 0, 2)
	if next.EmailVerified && (!current.EmailVerified || next.Email != current.Email) {
		becameVerified := !current.EmailVerified
		event, err := identityProjectionFact(next, "identity.email_verified.v1", observed.UpdatedAt, &becameVerified)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if advanced && current.PasswordCredentialUpdatedAt != nil {
		event, err := identityProjectionFact(next, "identity.password_changed.v1", *next.PasswordCredentialUpdatedAt, nil)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

// SecondFactorChange is the method audits and the security notice (L252) for a change of the captured second factors,
// read as "<type>:<time set up>" stamps; nothing while they are first captured (no prior) or in an initial projection.
// The platform observed the change at the provider and cannot tell who made it, so the audit is the system's; a support
// reset keeps its own attributed audit.
func SecondFactorChange(actor uuid.UUID, prior, next []string, at time.Time, initial bool) ([]*audit.Write, []kind.OutboxEvent, error) {
	if initial || prior == nil || slices.Equal(prior, next) {
		return nil, nil, nil
	}
	var entries []*audit.Write
	for _, method := range []identity.SecondFactorCredential{identity.SecondFactorTOTP, identity.SecondFactorWebAuthn, identity.SecondFactorRecovery} {
		of := func(stamps []string) []string {
			return slices.DeleteFunc(slices.Clone(stamps), func(stamp string) bool { return !strings.HasPrefix(stamp, string(method)+":") })
		}
		if slices.Equal(of(prior), of(next)) {
			continue
		}
		payload, _ := json.Marshal(map[string]string{"method": string(method)})
		entries = append(entries, &audit.Write{Category: audit.CategoryAuthentication, Action: "second_factor_changed",
			Outcome: audit.OutcomeCompleted, InitiatorRole: audit.InitiatorSystem, SubjectID: &actor, Payload: payload})
	}
	event, err := identityProjectionFact(IdentityProjection{ActorID: actor}, "identity.second_factor_changed.v1", at, nil)
	return entries, []kind.OutboxEvent{event}, err
}

func identityProjectionFact(current IdentityProjection, event string, position time.Time, becameVerified *bool) (kind.OutboxEvent, error) {
	if position.IsZero() {
		return kind.OutboxEvent{}, fmt.Errorf("identity fact requires a provider capture position: %w", domain.ErrInvalid)
	}
	payload := map[string]any{
		"refs":        map[string][]uuid.UUID{"actors": {current.ActorID}, "subjects": {current.ActorID}},
		"actor_facts": map[string]any{}, "capture_position": position.UTC().Format(time.RFC3339Nano),
	}
	if becameVerified != nil {
		payload["became_verified"] = *becameVerified
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return kind.OutboxEvent{}, err
	}
	return kind.OutboxEvent{Kind: event, AggregateID: current.ActorID, Payload: raw}, nil
}
