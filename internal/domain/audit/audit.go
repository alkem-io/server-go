// Package audit is the append-only record of identity and platform operations
// (audit_entry). Entries are facts, never mutated.
package audit

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type Category string

const (
	CategoryAuthentication       Category = "authentication"
	CategoryEmailChange          Category = "email_change"
	CategoryPasswordChange       Category = "password_change"
	CategoryIdentityProvisioning Category = "identity_provisioning"
)

type InitiatorRole string

const (
	InitiatorSelf          InitiatorRole = "self"
	InitiatorSystem        InitiatorRole = "system"
	InitiatorService       InitiatorRole = "service"
	InitiatorPlatformAdmin InitiatorRole = "platform_admin"
)

type Outcome string

const (
	OutcomeConfigurationChanged  Outcome = "configuration_changed"
	OutcomeRequested             Outcome = "requested"
	OutcomeCompleted             Outcome = "completed"
	OutcomeFailed                Outcome = "failed"
	OutcomePending               Outcome = "pending"
	OutcomeCommitted             Outcome = "committed"
	OutcomeRolledBack            Outcome = "rolled_back"
	OutcomeDriftDetected         Outcome = "drift_detected"
	OutcomeDriftResolved         Outcome = "drift_resolved"
	OutcomeDriftResolutionFailed Outcome = "drift_resolution_failed"
	OutcomeSecuritySignalFailed  Outcome = "security_signal_failed"
	OutcomeCreated               Outcome = "created"
	OutcomeLinked                Outcome = "linked"
	OutcomeRefused               Outcome = "refused"
)

type Write struct {
	ID            uuid.UUID
	Category      Category
	Action        string
	SubjectID     *uuid.UUID // soft ref
	InitiatorRole InitiatorRole
	Outcome       Outcome
	CorrelationID *uuid.UUID
	Payload       json.RawMessage // details incl. failure_reason
	CreatedAt     time.Time
	// Initiator credits this actor instead of the bound requester; the effective actor stays the bound one.
	// Honoured by Append.
	Initiator *uuid.UUID
	// RoleOwners asks Append to record as the initiator role the first of these platform roles the effective actor
	// holds unexpired, named as AuthorisingRole names it, within the statement that writes the entry. An
	// InitiatorRole already set wins. Honoured by Append.
	RoleOwners []string
}

type Entry struct {
	Write
	InitiatorID      *uuid.UUID // soft ref, derived from the bound requester
	EffectiveActorID uuid.UUID  // derived from the bound effective actor
}

type Repository interface {
	// BeginIntent records a requested fact whose correlation is its own durable id.
	BeginIntent(ctx context.Context, e *Write) error
	Append(ctx context.Context, e *Write) error
	FindByID(ctx context.Context, id uuid.UUID) (*Entry, error)
	HasOutcome(ctx context.Context, category Category, action string, correlation uuid.UUID, outcome Outcome) (bool, error)
	// FindBySubject pages newest-first; before = nil starts at the newest.
	FindBySubject(ctx context.Context, subjectID uuid.UUID, category Category, before *time.Time, limit int32) ([]*Entry, error)
	// FindCorrelated is the earliest entry for the subject in the category with the correlation; domain.ErrNotFound
	// when there is none.
	FindCorrelated(ctx context.Context, subject uuid.UUID, category Category, correlation uuid.UUID) (*Entry, error)
	// AuthorisingRole names, for the bound effective actor, the first of owners (platform role names, by name) it
	// holds unexpired on the platform, as "platform_" + the role with '-' as '_'. It is "" when subject is that
	// actor (an action on oneself) or when it holds none. Ask it only after the action was admitted.
	AuthorisingRole(ctx context.Context, subject *uuid.UUID, owners ...string) (InitiatorRole, error)
}
