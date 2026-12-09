package credential

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type InvitationStatus string

const (
	InvitationPending  InvitationStatus = "PENDING"
	InvitationAccepted InvitationStatus = "ACCEPTED"
	InvitationRejected InvitationStatus = "REJECTED"
	InvitationRevoked  InvitationStatus = "REVOKED"
)

// Invitation invites a registered actor into a context entity. The context
// is the community shim (workflow); the credentials minted on acceptance
// scope to the real entity (space).
type Invitation struct {
	ID              uuid.UUID
	ContextEntityID uuid.UUID
	InvitedActorID  uuid.UUID
	InviterActorID  *uuid.UUID // nil after inviter deletion (GDPR)
	Role            Role
	WelcomeMessage  *string
	InvitedToParent bool
	ExtraRoles      []Role
	Status          InvitationStatus
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type PlatformInvitationStatus string

const (
	PlatformInvitationPending  PlatformInvitationStatus = "PENDING"
	PlatformInvitationAccepted PlatformInvitationStatus = "ACCEPTED"
	PlatformInvitationRevoked  PlatformInvitationStatus = "REVOKED"
)

// PlatformInvitation is an email invitation for a not-yet-registered user.
type PlatformInvitation struct {
	ID              uuid.UUID
	Email           string
	FirstName       *string
	LastName        *string
	InviterActorID  *uuid.UUID
	ContextEntityID *uuid.UUID
	WelcomeMessage  *string
	Role            *Role
	ExtraRoles      []Role
	InvitedToParent bool
	Status          PlatformInvitationStatus
	ProfileCreated  bool
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type ApplicationStatus string

const (
	ApplicationPending  ApplicationStatus = "PENDING"
	ApplicationApproved ApplicationStatus = "APPROVED"
	ApplicationRejected ApplicationStatus = "REJECTED"
	ApplicationArchived ApplicationStatus = "ARCHIVED"
)

// Application is a membership request. At most one PENDING application per
// (context, applicant); decided rows remain as history.
type Application struct {
	ID                uuid.UUID
	ContextEntityID   uuid.UUID
	ApplicantEntityID uuid.UUID
	Status            ApplicationStatus
	// QuestionsAnswers: [{question, answer}] — the form definition lives in
	// space settings (membership section).
	QuestionsAnswers json.RawMessage
	CreatedAt        time.Time
	UpdatedAt        time.Time
}
