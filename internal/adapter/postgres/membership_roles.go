package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type membershipRoles struct {
	*transaction
	*planRepo
}

func (t *transaction) MembershipRoles() app.MembershipRoleRepository {
	return membershipRoles{transaction: t, planRepo: &planRepo{s: t.Store}}
}

func (r membershipRoles) ReadAccountProgramPlan(ctx context.Context, actor uuid.UUID, name string) (app.AccountProgramPlan, error) {
	row, err := r.q.ReadAccountProgramPlan(ctx, sqlc.ReadAccountProgramPlanParams{Actor: actor, Name: name})
	return app.AccountProgramPlan{Account: row.Account, Plan: row.Plan, Assignments: row.Assignments}, mapErr(err)
}

func (r membershipRoles) ServiceRoleEligible(ctx context.Context, actor uuid.UUID) (bool, error) {
	ok, err := r.q.MembershipServiceRoleEligible(ctx, actor)
	return ok, mapErr(err)
}

func (r membershipRoles) Subject(ctx context.Context, resource, target uuid.UUID) (app.RoleChangeSubject, error) {
	row, err := r.q.RoleChangeSubject(ctx, sqlc.RoleChangeSubjectParams{Resource: resource, Target: target})
	if err != nil {
		return app.RoleChangeSubject{}, mapErr(err)
	}
	subject := app.RoleChangeSubject{ResourceType: row.ResourceType, TargetType: row.TargetType, Shortcut: row.Shortcut,
		EntryRole: row.EntryRole, TargetActive: row.TargetActive, Accounts: row.Accounts, Parent: row.ParentID}
	if len(row.AccountPlans) == 0 {
		return subject, nil
	}
	err = json.Unmarshal(row.AccountPlans, &subject.AccountPlans)
	return subject, err
}

func (r membershipRoles) Roles(ctx context.Context, resource, target uuid.UUID, requested []string) ([]app.RoleDeclaration, error) {
	rows, err := r.q.RoleChangeRoles(ctx, sqlc.RoleChangeRolesParams{Resource: resource, Target: target, Roles: requested})
	if err != nil {
		return nil, mapErr(err)
	}
	out := make([]app.RoleDeclaration, len(rows))
	for i, row := range rows {
		out[i] = app.RoleDeclaration{Role: row.Role, GrantPrivilege: row.GrantPrivilege, RevokePrivilege: row.RevokePrivilege, RequiresEntryRole: row.RequiresEntryRole,
			CountScope: row.CountScope, Held: row.Held, Unexpired: row.Unexpired, Requested: row.Position != nil, Declared: row.Declared,
			Placement: row.Placement, CapsAgree: row.CapsAgree, MaxHolders: row.MaxHolders, MinHolders: row.MinHolders, Credential: row.Credential}
	}
	return out, nil
}

func (r membershipRoles) Credentials(ctx context.Context, resource, target uuid.UUID) ([]app.HeldCredential, error) {
	rows, err := r.q.RoleChangeCredentials(ctx, sqlc.RoleChangeCredentialsParams{Resource: resource, Target: target})
	if err != nil {
		return nil, mapErr(err)
	}
	out := make([]app.HeldCredential, len(rows))
	for i, row := range rows {
		out[i] = app.HeldCredential{ID: row.ID, Actor: row.ActorID, Role: row.Role}
	}
	return out, nil
}

func (r membershipRoles) Usage(ctx context.Context, resource uuid.UUID, actorType string, roles, countScopes []string, exclude uuid.UUID, activeOnly bool) ([]int64, error) {
	rows, err := r.q.MembershipRoleUsage(ctx, sqlc.MembershipRoleUsageParams{Resource: resource, ActorType: actorType,
		Roles: roles, CountScopes: countScopes, ExcludeActor: &exclude, ActiveOnly: activeOnly})
	if err != nil {
		return nil, mapErr(err)
	}
	out := make([]int64, len(rows))
	for i, row := range rows {
		out[i] = row.Holders
	}
	return out, nil
}

func (r membershipRoles) RevokeEntryDependents(ctx context.Context, actor, resource uuid.UUID, role string) ([]uuid.UUID, error) {
	rows, err := r.q.RevokeEntryDependents(ctx, sqlc.RevokeEntryDependentsParams{Actor: actor, Resource: resource, Role: role})
	if err != nil {
		return nil, mapErr(err)
	}
	var changes adminChanges
	deleted := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		deleted[i] = row.ID
		changes.write(ctx, row.ActorID, row.ResourceID, row.Role, row.ResourceType)
	}
	return deleted, mapErr(changes.follow(ctx, r.q))
}

func (r membershipRoles) OffererCanInvite(ctx context.Context, resource, offerer uuid.UUID) (bool, error) {
	can, err := r.q.OffererCanInvite(ctx, sqlc.OffererCanInviteParams{Resource: resource, Offerer: offerer})
	return can, mapErr(err)
}

func (r membershipRoles) ActorFacts(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]app.ActorFact, error) {
	rows, err := r.q.RoleChangeActorFacts(ctx, ids)
	if err != nil {
		return nil, mapErr(err)
	}
	out := make(map[uuid.UUID]app.ActorFact, len(rows))
	for _, row := range rows {
		out[row.ID] = app.ActorFact{DisplayName: row.DisplayName, Handle: row.Handle, ActorType: row.ActorType}
	}
	return out, nil
}

// DirectCandidates checks the declared direct grant and, outside the platform, resource READ before reading candidates.
func (s *Store) DirectCandidates(ctx context.Context, resource uuid.UUID, role string, actorType, terms *string) ([]app.DirectCandidate, map[app.AuthorizationPrivilege]bool, error) {
	var candidates []app.DirectCandidate
	allowed := map[app.AuthorizationPrivilege]bool{}
	err := s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		privileges, err := bound.q.RoleGrantPrivileges(ctx, sqlc.RoleGrantPrivilegesParams{Resource: resource, Role: role, ActorType: actorType})
		if err != nil {
			return mapErr(err)
		}
		if len(privileges) == 0 {
			return fmt.Errorf("role %q is not declared on this resource: %w", role, domain.ErrInvalid)
		}
		allowed, err = directCandidatePrivileges(ctx, bound, resource, privileges)
		if err != nil {
			return err
		}
		rows, err := bound.q.DirectCandidates(ctx, sqlc.DirectCandidatesParams{Resource: resource, Role: role, ActorType: actorType, Terms: terms})
		if err != nil {
			return mapErr(err)
		}
		candidates = make([]app.DirectCandidate, len(rows))
		for i, row := range rows {
			candidates[i] = app.DirectCandidate{ID: row.ID, DisplayName: row.DisplayName, GrantPrivilege: app.AuthorizationPrivilege(row.GrantPrivilege),
				Active: row.Active, Declared: row.Declared, Placement: row.Placement, EntryHeld: row.EntryHeld, ParentHeld: row.ParentHeld, Held: row.Held,
				Unpromoted: row.Unpromoted}
		}
		return nil
	})
	return candidates, allowed, err
}

func directCandidatePrivileges(ctx context.Context, auth app.BoundAuthorization, resource uuid.UUID, privileges []string) (map[app.AuthorizationPrivilege]bool, error) {
	read := app.AuthorizationPrivilege(credential.PrivilegeRead().String())
	demands := make([]app.AuthorizationDemand, 0, len(privileges)+1)
	if resource != entity.PlatformID {
		demands = append(demands, app.AuthorizationDemand{Target: resource, Privilege: read})
	}
	for _, privilege := range privileges {
		demands = append(demands, app.AuthorizationDemand{Target: resource, Privilege: app.AuthorizationPrivilege(privilege)})
	}
	decisions, err := auth.EvaluateAuthorization(ctx, demands, false)
	if err != nil {
		return nil, err
	}
	allowed := make(map[app.AuthorizationPrivilege]bool, len(privileges))
	readable := resource == entity.PlatformID
	for _, d := range decisions {
		if d.Privilege == read {
			readable = d.Allowed
			continue
		}
		allowed[d.Privilege] = d.Allowed
	}
	if !readable {
		return nil, domain.ErrNotFound
	}
	return allowed, nil
}
