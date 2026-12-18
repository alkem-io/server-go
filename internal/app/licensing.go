package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type PlanRepository interface {
	ReadScope
	GetPlans(ctx context.Context, scope *AuthorizationEntityType) ([]*Plan, error)
	GetPlanByID(ctx context.Context, id uuid.UUID) (*Plan, error)
	UpsertPlan(ctx context.Context, input UpsertPlanInput) (uuid.UUID, error)
	DeletePlan(ctx context.Context, id uuid.UUID) error
	AssignPlan(ctx context.Context, input AssignPlanInput) (*PlanAssignment, error)
	RevokePlan(ctx context.Context, id uuid.UUID) error
	GetPlanAssignment(ctx context.Context, id uuid.UUID) (*PlanAssignment, error)
	GetTargetEntityType(ctx context.Context, id uuid.UUID) (AuthorizationEntityType, error)
}

// SpaceEntitlement is a single entitlement row from space_entitlements(p_space).
type SpaceEntitlement struct {
	Name     string
	Quantity *int32
	Usage    *int32
}

// SpacePlanAssignment is one plan_assignment row of a space or an account, with its whole plan.
type SpacePlanAssignment struct {
	ID          uuid.UUID
	Plan        *Plan
	AssignedAt  time.Time
	ExpiresAt   *time.Time
	ExternalRef *string
}

type Plan struct {
	ID              uuid.UUID
	Name            string
	Scope           AuthorizationEntityType
	Tier            *string
	SortOrder       int32
	Enabled         bool
	RequiresContact bool
	AutoAssignTo    []string
	Pricing         json.RawMessage
	Entitlements    []PlanEntitlement
}

type PlanEntitlement struct {
	Name     string
	Quantity *int32
}

type PlanAssignment struct {
	ID             uuid.UUID
	PlanID         uuid.UUID
	TargetEntityID uuid.UUID
	AssignedBy     *uuid.UUID
	AssignedAt     time.Time
	ExpiresAt      *time.Time
	ExternalRef    *string
}

type UpsertPlanInput struct {
	ID              *uuid.UUID
	Name            string
	Scope           AuthorizationEntityType
	Tier            *string
	SortOrder       *int32
	Enabled         *bool
	RequiresContact *bool
	AutoAssignTo    []string
	Pricing         json.RawMessage
	// JSON array of {"entitlement":string,"quantity":int|null} rows
	Entitlements json.RawMessage
}

type AssignPlanInput struct {
	PlanID      uuid.UUID
	TargetID    uuid.UUID
	ActorID     *uuid.UUID
	ExpiresAt   *time.Time
	ExternalRef *string
}

type PlanService struct {
	Repo  PlanRepository
	Guard Guard
}

// Plans returns the plan catalogue, disabled plans included; the scope filter is optional.
func (s *PlanService) Plans(ctx context.Context, scope *AuthorizationEntityType) ([]*Plan, error) {
	return readDocument(ctx, s.Repo, func(ctx context.Context) ([]*Plan, error) {
		if err := s.readCatalog(ctx); err != nil {
			return nil, err
		}
		return s.Repo.GetPlans(ctx, scope)
	})
}

// GetPlanByID returns one plan of the catalogue.
func (s *PlanService) GetPlanByID(ctx context.Context, id uuid.UUID) (*Plan, error) {
	return readDocument(ctx, s.Repo, func(ctx context.Context) (*Plan, error) {
		if err := s.readCatalog(ctx); err != nil {
			return nil, err
		}
		return s.Repo.GetPlanByID(ctx, id)
	})
}

// readCatalog is the catalogue's one gate: READ on the licensing umbrella node, which registered users hold (grant 206).
func (s *PlanService) readCatalog(ctx context.Context) error {
	allowed, err := s.Guard.CheckPrivileges(ctx, VerdictActor(ctx), []uuid.UUID{entity.LicensingID}, []credential.Privilege{credential.PrivilegeRead()})
	if err != nil {
		return err
	}
	if !allowed[0] {
		return domain.ErrForbidden
	}
	return nil
}

// UpsertPlan creates or updates a definition on the licensing umbrella.
func (s *PlanService) UpsertPlan(ctx context.Context, input UpsertPlanInput) (*Plan, error) {
	privilege := credential.PrivilegeCreate()
	if input.ID != nil {
		privilege = credential.PrivilegeUpdate()
	}
	if _, err := checkVisibleAction(ctx, s.Guard, entity.LicensingID, privilege); err != nil {
		return nil, err
	}
	id, err := s.Repo.UpsertPlan(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("upsertPlan: %w", err)
	}
	plan, err := s.Repo.GetPlanByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("upsertPlan read-back: %w", err)
	}
	return plan, nil
}

// DeletePlan removes an unused definition under DELETE on licensing.
func (s *PlanService) DeletePlan(ctx context.Context, id uuid.UUID) error {
	if _, err := checkVisibleAction(ctx, s.Guard, entity.LicensingID, credential.PrivilegeDelete()); err != nil {
		return err
	}
	return s.Repo.DeletePlan(ctx, id)
}

// AssignPlan creates a plan assignment on a target entity (account or space).
// The plan's scope must match the target type.
func (s *PlanService) AssignPlan(ctx context.Context, input AssignPlanInput) (*PlanAssignment, error) {
	actor := ActorFrom(ctx)
	if err := s.assignmentAuthority(ctx, input.TargetID); err != nil {
		return nil, err
	}

	plan, err := s.Repo.GetPlanByID(ctx, input.PlanID)
	if err != nil {
		return nil, fmt.Errorf("assignPlan plan lookup: %w", err)
	}
	entityType, err := s.Repo.GetTargetEntityType(ctx, input.TargetID)
	if err != nil {
		return nil, fmt.Errorf("assignPlan entity lookup: %w", err)
	}
	if plan.Scope != entityType {
		return nil, &ValidationError{Message: fmt.Sprintf("plan scope %q does not match target entity type %q", strings.ToUpper(string(plan.Scope)), entityType), Cause: domain.ErrInvalid}
	}

	actorID := actor.Effective
	input.ActorID = &actorID
	return s.Repo.AssignPlan(ctx, input)
}

// RevokePlan removes a plan assignment under the same authority as assignment.
func (s *PlanService) RevokePlan(ctx context.Context, id uuid.UUID) error {
	assignment, err := s.Repo.GetPlanAssignment(ctx, id)
	if err != nil {
		return err
	}
	if err := s.assignmentAuthority(ctx, assignment.TargetEntityID); err != nil {
		return err
	}
	return s.Repo.RevokePlan(ctx, id)
}

// The target's READ_META verdict masks its existence. GRANT on licensing authorizes the write.
func (s *PlanService) assignmentAuthority(ctx context.Context, target uuid.UUID) error {
	answers, err := s.Guard.CheckPrivileges(ctx, VerdictActor(ctx), []uuid.UUID{target}, []credential.Privilege{credential.PrivilegeReadMeta()})
	if err != nil {
		return err
	}
	if !answers[0] {
		return domain.ErrNotFound
	}
	_, err = checkVisibleAction(ctx, s.Guard, entity.LicensingID, credential.PrivilegeGrant())
	return err
}
