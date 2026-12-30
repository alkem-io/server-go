package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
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

func (r membershipRoles) DropUnreadableOrganizationNotices(ctx context.Context, actor, organization uuid.UUID) error {
	return mapErr(r.q.DropUnreadableOrganizationNotices(ctx, sqlc.DropUnreadableOrganizationNoticesParams{Actor: actor, Organization: organization}))
}

func (r membershipRoles) RevokeEntryDependents(ctx context.Context, actor, resource uuid.UUID, role string) ([]uuid.UUID, error) {
	return r.revokeEntryDependents(ctx, []uuid.UUID{actor}, []uuid.UUID{resource}, []string{role})
}

// revokeEntryDependents takes the removed credentials as parallel actors, resources and roles.
func (s *BoundStore) revokeEntryDependents(ctx context.Context, actors, resources []uuid.UUID, roles []string) ([]uuid.UUID, error) {
	if len(actors) == 0 {
		return nil, nil
	}
	rows, err := s.q.RevokeEntryDependents(ctx, sqlc.RevokeEntryDependentsParams{Actors: actors, Resources: resources, Roles: roles})
	if err != nil {
		return nil, mapErr(err)
	}
	var changes adminChanges
	deleted := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		deleted[i] = row.ID
		changes.write(ctx, row.ActorID, row.ResourceID, row.Role, row.ResourceType)
	}
	return deleted, mapErr(changes.follow(ctx, s))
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

// DirectScan opens one request's DIRECT candidate scan from input's cursor. Each round reads, in one snapshot, span
// candidates after the scan position and hands over the ones setRoles would accept from the caller; the position moves
// past every candidate read, rejected ones included, and stays in the scan, so a rejected row never leaves the store.
// The caller's verdicts on the grant privileges are read by the first round and serve the later ones of the request. A
// grant revoked between two rounds only decides whether this page still shows candidates the caller could see when the
// request began, as if it were revoked a few milliseconds later; nothing is written and no invariant depends on it.
func (s *Store) DirectScan(input app.MembershipListInput) func(context.Context, int) (app.RoundRead[app.DirectCandidate], map[app.AuthorizationPrivilege]bool, error) {
	var allowed map[app.AuthorizationPrivilege]bool
	resource, role := input.Resource, *input.Role
	params := sqlc.DirectCandidatesParams{Resource: resource, Role: role, ActorType: input.ActorType, Terms: input.Terms,
		AfterID: input.AfterID, AfterUnpromoted: input.AfterUnpromoted, AfterName: input.AfterName}
	return func(ctx context.Context, span int) (read app.RoundRead[app.DirectCandidate], _ map[app.AuthorizationPrivilege]bool, err error) {
		err = s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
			// the caller's verdict on each grant privilege of the role is the request's: the first round reads it and the
			// later rounds of the same request reuse it
			if allowed == nil {
				privileges, err := bound.q.RoleGrantPrivileges(ctx, sqlc.RoleGrantPrivilegesParams{Resource: resource, Role: role})
				if err != nil {
					return mapErr(err)
				}
				if len(privileges) == 0 {
					return fmt.Errorf("role %q is not declared on this resource: %w", role, domain.ErrInvalid)
				}
				demands := make([]app.AuthorizationDemand, len(privileges))
				for i, privilege := range privileges {
					demands[i] = app.AuthorizationDemand{Target: resource, Privilege: app.AuthorizationPrivilege(privilege)}
				}
				decisions, err := bound.EvaluateAuthorization(ctx, demands, false)
				if err != nil {
					return err
				}
				allowed = map[app.AuthorizationPrivilege]bool{}
				for _, d := range decisions {
					allowed[d.Privilege] = d.Allowed
					if d.Allowed {
						params.Allowed = append(params.Allowed, string(d.Privilege))
					}
				}
			}
			params.PageLimit = int32(span) //nolint:gosec // spans start at the clamped page size
			rows, err := bound.q.DirectCandidates(ctx, params)
			if err != nil {
				return mapErr(err)
			}
			for _, row := range rows {
				params.AfterID, params.AfterName, params.AfterUnpromoted = &row.ID, &row.DisplayName, &row.Unpromoted
				if row.Eligible {
					read.Rows = append(read.Rows, app.DirectCandidate{ID: row.ID, DisplayName: row.DisplayName, Unpromoted: row.Unpromoted})
				}
			}
			read.Read = len(rows)
			return nil
		})
		return read, allowed, err
	}
}
