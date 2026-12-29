package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

// MembershipRoleRepository reads and writes one setRoles intent inside its bound transaction.
type MembershipRoleRepository interface {
	BoundAuthorization
	Subject(ctx context.Context, resource, target uuid.UUID) (RoleChangeSubject, error)
	Roles(ctx context.Context, resource, target uuid.UUID, requested []string) ([]RoleDeclaration, error)
	// Credentials are the target's credentials under the resource.
	Credentials(ctx context.Context, resource, target uuid.UUID) ([]HeldCredential, error)
	Usage(ctx context.Context, resource uuid.UUID, actorType string, roles, countScopes []string, exclude uuid.UUID, activeOnly bool) ([]int64, error)
	// RevokeEntryDependents removes what a removed entry role takes with it (the subtree below, the roles requiring it)
	// and returns the deleted credentials.
	RevokeEntryDependents(ctx context.Context, actor, resource uuid.UUID, role string) ([]uuid.UUID, error)
	// DropUnreadableOrganizationNotices deletes the actor's organisation admin notices once it no longer holds GRANT on it.
	DropUnreadableOrganizationNotices(ctx context.Context, actor, organization uuid.UUID) error
	// OffererCanInvite is whether the offering actor still holds INVITE on the resource.
	OffererCanInvite(ctx context.Context, resource, offerer uuid.UUID) (bool, error)
	ActorFacts(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]ActorFact, error)
	ServiceRoleEligible(context.Context, uuid.UUID) (bool, error)
	ReadAccountProgramPlan(context.Context, uuid.UUID, string) (AccountProgramPlan, error)
	AssignPlan(context.Context, AssignPlanInput) (*PlanAssignment, error)
	RevokePlan(context.Context, uuid.UUID) error
}

type AccountProgramPlan struct {
	Account     uuid.UUID
	Plan        *uuid.UUID
	Assignments []uuid.UUID
}

type RoleChangeSubject struct {
	ResourceType, TargetType, Shortcut, EntryRole string
	Parent                                        uuid.UUID // the resource's parent entity
	TargetActive                                  bool
	Accounts                                      []uuid.UUID
	AccountPlans                                  map[string]string
}

// RoleDeclaration is one requested or held role with its winning credential_allowed_role row.
type RoleDeclaration struct {
	Role, GrantPrivilege, RevokePrivilege, RequiresEntryRole, CountScope string
	Held, Unexpired, Requested, Declared, Placement, CapsAgree           bool
	MaxHolders                                                           *int32
	MinHolders                                                           int32      // 0: no floor
	Credential                                                           *uuid.UUID // stored credential, including an explicitly requested expired role
}

// OrganizationRoleLimitError identifies a refused change to an organization's Admin or Owner count.
type OrganizationRoleLimitError struct {
	Role    string
	Limit   int32
	Minimum bool
}

func (e *OrganizationRoleLimitError) Error() string {
	if e.Minimum {
		return fmt.Sprintf("the minimum for organization role %q is %d", e.Role, e.Limit)
	}
	return fmt.Sprintf("the maximum for organization role %q is %d", e.Role, e.Limit)
}

func (e *OrganizationRoleLimitError) Unwrap() []error {
	if e.Minimum {
		return []error{domain.ErrInvalid}
	}
	return []error{ErrMembershipRoleLimit, domain.ErrConflict}
}

type HeldCredential struct {
	ID    uuid.UUID `json:"id"`
	Actor uuid.UUID `json:"actor"`
	Role  string    `json:"role"`
}

type ActorFact struct {
	DisplayName string  `json:"display_name"`
	Handle      *string `json:"handle"`
	ActorType   string  `json:"actor_type"`
}

// DirectCandidate is one actor of the DIRECT picker with the predicates setRoles would apply to it.
type DirectCandidate struct {
	ID                                                       uuid.UUID
	DisplayName                                              string
	GrantPrivilege                                           AuthorizationPrivilege
	Active, Declared, Placement, EntryHeld, ParentHeld, Held bool
	Unpromoted                                               bool // no true promote fact: listed after the promoted
}

type DirectCandidateRepository interface {
	DirectCandidates(ctx context.Context, resource uuid.UUID, role string, actorType, terms *string) ([]DirectCandidate, map[AuthorizationPrivilege]bool, error)
}

type MembershipRoleService struct {
	Tx         Transactor
	Candidates DirectCandidateRepository
	Reader     SubtreeRepository
}

// roleChangeTypes are the membership scopes setRoles serves; platform roles go through setPlatformRoles,
// and each scope's audit category is the one declared for it.
var roleChangeTypes = map[string]audit.Category{
	"space": "space", "organization": "organization_administration", "account": "organization_administration",
	"platform": "platform_role_assignment",
}

// roleChangeOwners are the platform roles owning a role change per scope; a space or an account has none.
var roleChangeOwners = map[string][]string{"platform": {"roles-admin", "users-admin"}, "organization": {"support"}}

// SetRoles makes the target's roles on the resource exactly the requested set.
func (s *MembershipRoleService) SetRoles(ctx context.Context, resource, target uuid.UUID, roles []string) error {
	return s.setRoles(ctx, resource, target, roles, "set_roles", nil)
}

const setPlatformRoles = "set_platform_roles"

func (s *MembershipRoleService) SetPlatformRoles(ctx context.Context, target uuid.UUID, roles []string) error {
	return s.setRoles(ctx, entity.PlatformID, target, roles, setPlatformRoles, nil)
}

func (s *MembershipRoleService) SetPlatformRole(ctx context.Context, target uuid.UUID, role string, held bool) error {
	return s.setRoles(ctx, entity.PlatformID, target, []string{role}, setPlatformRoles, &held)
}

func (s *MembershipRoleService) setRoles(ctx context.Context, resource, target uuid.UUID, roles []string, action string, singleRoleHeld *bool) error {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Effective == uuid.Nil {
		return domain.ErrForbidden
	}
	if resource == uuid.Nil || target == uuid.Nil || slices.Contains(roles, "") ||
		resource == entity.PlatformID && action != setPlatformRoles {
		return domain.ErrInvalid
	}
	return s.run(ctx, &roleChange{action: action, resource: resource, target: target, requested: roles, singleRoleHeld: singleRoleHeld})
}

// Leave removes one declared role from the effective actor, or leaves the community entirely.
// A named other subject can leave a community or drop organization associate under GRANT on that subject.
func (s *MembershipRoleService) Leave(ctx context.Context, resource uuid.UUID, subject *uuid.UUID, role *string) error {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Effective == uuid.Nil {
		return domain.ErrForbidden
	}
	if resource == uuid.Nil || subject != nil && *subject == uuid.Nil {
		return domain.ErrInvalid
	}
	change := &roleChange{action: "leave", resource: resource, target: *cmp.Or(subject, &actor.Effective), requested: []string{}}
	if role != nil {
		switch *role {
		case "", "invitee", "inviter", "guest-viewer", "guest-contributor":
			return domain.ErrInvalid
		}
		if change.target != actor.Effective && *role != "associate" {
			return domain.ErrForbidden
		}
		change.removeRole = *role
	}
	return s.run(ctx, change)
}

// run applies the change, or refuses it. A rule refusal of a platform change commits its refused entry alone and is
// returned after the transaction; a failure to write that entry is logged and does not replace it.
func (s *MembershipRoleService) run(ctx context.Context, change *roleChange) error {
	var refused error
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		refused = nil // a retry re-runs the callback
		c := *change
		c.tx, c.repo = tx, tx.MembershipRoles()
		resource, target := c.resource, c.target
		if err := c.read(ctx); err != nil {
			return err
		}
		var err error
		if c.action == setPlatformRoles || c.removeRole != "" {
			for _, d := range c.plan.removes {
				c.sources = append(c.sources, HeldCredential{ID: *d.Credential, Actor: target, Role: d.Role})
			}
		} else if c.sources, err = c.repo.Credentials(ctx, resource, target); err != nil {
			return err
		}
		if err := c.authorize(ctx); err != nil {
			return err
		}
		changed, refusal, err := c.admit(ctx)
		if refusal != nil {
			refused = refusal
			return c.record(ctx, audit.OutcomeRefused, map[string]any{"rejectedRule": refusal.Error()})
		}
		if err != nil || !changed {
			return err
		}
		if c.action == "leave" && len(c.plan.removes) == 0 {
			return fmt.Errorf("the actor holds no role here: %w", domain.ErrInvalid)
		}
		return c.apply(ctx)
	})
	if refused != nil { // the caller is refused whether or not the record of the refusal was written
		if err != nil {
			RequestLogger(ctx).Error("audit of a refused role change failed", zap.Error(err))
		}
		return refused
	}
	return err
}

// admit runs the rule steps after authorization; changed is false for a change with nothing to do. refusal is a
// refusal the trail keeps: on a platform change, one by admitPlatform or by floor's holder minimum.
func (c *roleChange) admit(ctx context.Context) (changed bool, refusal, err error) {
	if err := c.place(ctx); err != nil || c.action != "leave" && len(c.plan.adds)+len(c.plan.removes) == 0 {
		return false, nil, err
	}
	if c.action == "leave" && c.removeRole == "" && c.target == ActorFrom(ctx).Effective && !slices.ContainsFunc(c.declarations, func(d RoleDeclaration) bool {
		return d.Role == c.subject.EntryRole && d.Unexpired
	}) {
		return false, nil, domain.ErrForbidden
	}
	if c.action == setPlatformRoles {
		err = c.admitPlatform(ctx)
	}
	if err == nil {
		err = c.floor(ctx)
	}
	// Only a rule refusal is recorded: a database failure in these steps still rolls back.
	if c.subject.ResourceType == "platform" && (errors.Is(err, domain.ErrInvalid) || errors.Is(err, domain.ErrForbidden)) {
		return false, err, nil
	}
	return err == nil, nil, err
}

type roleChange struct {
	action           string // the audit action and the gate
	tx               Transaction
	repo             MembershipRoleRepository
	resource, target uuid.UUID
	requested        []string
	singleRoleHeld   *bool
	removeRole       string
	subject          RoleChangeSubject
	category         audit.Category
	plan             roleChangePlan
	declarations     []RoleDeclaration
	sources          []HeldCredential
	deleted          []uuid.UUID // the credentials this intent's deletes returned
}

func (c *roleChange) read(ctx context.Context) error {
	subject, err := c.repo.Subject(ctx, c.resource, c.target)
	if err != nil {
		return err
	}
	if c.action == "leave" && c.removeRole == "" && subject.EntryRole == "" {
		return domain.ErrInvalid
	}
	category, ok := roleChangeTypes[subject.ResourceType]
	if !ok {
		return fmt.Errorf("setRoles on %s: %w", subject.ResourceType, domain.ErrInvalid)
	}
	declarations, err := c.repo.Roles(ctx, c.resource, c.target, c.requested)
	if err != nil {
		return err
	}
	if c.singleRoleHeld != nil {
		// RoleChangeRoles orders the requested row before the target's unchanged holdings.
		if !declarations[0].Declared {
			return fmt.Errorf("role %q is not declared on this resource: %w", c.requested[0], domain.ErrInvalid)
		}
		declarations[0].Requested = *c.singleRoleHeld
		for i := 1; i < len(declarations); i++ {
			declarations[i].Requested = declarations[i].Held
		}
	}
	if c.removeRole != "" {
		for i := range declarations {
			d := &declarations[i]
			if d.Held && d.Role != c.removeRole {
				d.Requested = true
				c.requested = append(c.requested, d.Role)
			}
		}
	}
	c.subject, c.category = subject, category
	c.declarations = declarations
	c.plan, err = planRoleChange(declarations)
	return err
}

type roleChangePlan struct {
	adds, removes []RoleDeclaration
	held          []string
	expired       []uuid.UUID
}

func roleNames(declarations []RoleDeclaration) []string {
	names := make([]string, len(declarations))
	for i, d := range declarations {
		names[i] = d.Role
	}
	return names
}

// planRoleChange orders additions so an entry role precedes the roles requiring it; kept roles satisfy the entry.
func planRoleChange(declarations []RoleDeclaration) (roleChangePlan, error) {
	var plan roleChangePlan
	available := map[string]bool{}
	var pending []RoleDeclaration
	for _, d := range declarations {
		if d.Held {
			plan.held = append(plan.held, d.Role)
		}
		switch {
		case d.Requested && !d.Declared:
			return plan, fmt.Errorf("role %q is not declared on this resource: %w", d.Role, domain.ErrInvalid)
		case d.Requested && d.Held:
			available[d.Role] = true
		case d.Requested:
			pending = append(pending, d)
			if d.Credential != nil { // regrant replaces just this expired credential's unique key
				plan.expired = append(plan.expired, *d.Credential)
			}
		case d.Held:
			plan.removes = append(plan.removes, d)
		}
	}
	for len(pending) > 0 {
		i := slices.IndexFunc(pending, func(d RoleDeclaration) bool { return d.RequiresEntryRole == "" || available[d.RequiresEntryRole] })
		if i < 0 {
			return plan, fmt.Errorf("role %q requires %q: %w", pending[0].Role, pending[0].RequiresEntryRole, domain.ErrInvalid)
		}
		available[pending[i].Role] = true
		plan.adds = append(plan.adds, pending[i])
		pending = slices.Delete(pending, i, i+1)
	}
	return plan, nil
}

// authorize asks the grant and revoke declarations for their respective role changes in one evaluator call.
func (c *roleChange) authorize(ctx context.Context) error {
	var demands []AuthorizationDemand
	if c.subject.ResourceType != "platform" {
		demands = append(demands, AuthorizationDemand{c.resource, AuthorizationPrivilege(credential.PrivilegeRead().String())})
	}
	switch {
	case c.action == "leave":
		if c.target == ActorFrom(ctx).Effective {
			demands = append(demands, AuthorizationDemand{c.resource, "SELF_LEAVE"})
			break
		}
		if c.removeRole != "" && c.subject.ResourceType != "organization" {
			return domain.ErrForbidden
		}
		demands = []AuthorizationDemand{{c.target, AuthorizationPrivilege(credential.PrivilegeRead().String())}, {c.target, "GRANT"}}
	case c.singleRoleHeld != nil:
		selected := c.declarations[0]
		privilege := selected.GrantPrivilege
		if !selected.Requested {
			privilege = selected.RevokePrivilege
			c.requested = []string{}
		}
		demands = append(demands, AuthorizationDemand{c.resource, AuthorizationPrivilege(privilege)})
	default:
		actor := ActorFrom(ctx)
		if c.subject.ResourceType == "organization" && slices.Contains([]uuid.UUID{actor.Requester, actor.Effective}, c.target) {
			demands = append(demands, AuthorizationDemand{c.resource, "GRANT"})
		}
		for _, d := range c.plan.adds {
			if d.GrantPrivilege == "" {
				return fmt.Errorf("role %q has no grant declaration: %w", d.Role, domain.ErrForbidden)
			}
			demands = append(demands, AuthorizationDemand{c.resource, AuthorizationPrivilege(d.GrantPrivilege)})
		}
		for _, d := range c.plan.removes {
			if d.RevokePrivilege == "" {
				return fmt.Errorf("role %q has no revoke declaration: %w", d.Role, domain.ErrForbidden)
			}
			demands = append(demands, AuthorizationDemand{c.resource, AuthorizationPrivilege(d.RevokePrivilege)})
		}
	}
	if len(demands) == 0 {
		return nil
	}
	return requireDecisions(ctx, c.repo, demands)
}

func (c *roleChange) admitPlatform(ctx context.Context) error {
	actor := ActorFrom(ctx)
	if c.target == actor.Requester || c.target == actor.Effective {
		return fmt.Errorf("a platform role change on oneself: %w", domain.ErrForbidden)
	}
	auditRole := slices.IndexFunc(c.declarations, func(d RoleDeclaration) bool { return d.Requested && d.Role == "audit-reader" })
	if auditRole >= 0 && slices.ContainsFunc(c.declarations, func(d RoleDeclaration) bool {
		return d.Requested && d.Role != "audit-reader" && d.GrantPrivilege == c.declarations[auditRole].GrantPrivilege
	}) {
		return fmt.Errorf("audit-reader is exclusive among platform roles: %w", domain.ErrInvalid)
	}
	if !slices.ContainsFunc(c.plan.adds, func(d RoleDeclaration) bool { return d.Role == "spaces-reader" }) {
		return nil
	}
	eligible, err := c.repo.ServiceRoleEligible(ctx, c.target)
	if err == nil && !eligible {
		return fmt.Errorf("spaces-reader requires a service profile: %w", domain.ErrInvalid)
	}
	return err
}

// floor refuses removing a holder a role's min_holders still needs: the holders left besides the target must reach it.
func (c *roleChange) floor(ctx context.Context) error {
	var floored, scopes []string
	var minima []int32
	for _, d := range c.plan.removes {
		minimum, scope := d.MinHolders, d.CountScope
		if c.action == "leave" && (d.Role == "owner" || d.Role == "admin") {
			minimum, scope = max(minimum, 1), "role"
		}
		if minimum > 0 {
			floored, scopes, minima = append(floored, d.Role), append(scopes, scope), append(minima, minimum)
		}
	}
	if len(floored) == 0 {
		return nil
	}
	holders, err := c.repo.Usage(ctx, c.resource, c.subject.TargetType, floored, scopes, c.target, c.subject.ResourceType == "platform")
	if err != nil {
		return err
	}
	for i, n := range holders {
		if n < int64(minima[i]) {
			return c.roleLimitError(floored[i], minima[i], true)
		}
	}
	return nil
}

// place admits each addition by direct placement or the existing-holder shortcut, then the holder maxima.
func (c *roleChange) place(ctx context.Context) error {
	if !c.subject.TargetActive {
		return fmt.Errorf("target is not an active actor: %w", domain.ErrForbidden)
	}
	if c.removeRole != "" && len(c.plan.removes) != 0 && !c.plan.removes[0].Declared {
		return domain.ErrInvalid
	}
	var capped, scopes []string
	var maxima []int32
	existing := slices.Contains(c.plan.held, c.subject.Shortcut)
	for _, d := range c.plan.adds {
		if c.action != setPlatformRoles && !d.Placement && !existing {
			return fmt.Errorf("role %q cannot be granted directly to this actor: %w", d.Role, domain.ErrForbidden)
		}
		if !d.CapsAgree {
			return fmt.Errorf("role %q: its declarations counted across the role disagree on its cap: %w", d.Role, domain.ErrInvalid)
		}
		if d.MaxHolders != nil {
			capped, scopes, maxima = append(capped, d.Role), append(scopes, d.CountScope), append(maxima, *d.MaxHolders)
		}
	}
	if len(capped) == 0 {
		return nil
	}
	holders, err := c.repo.Usage(ctx, c.resource, c.subject.TargetType, capped, scopes, c.target, false)
	if err != nil {
		return err
	}
	for i, n := range holders {
		if n >= int64(maxima[i]) {
			return c.roleLimitError(capped[i], maxima[i], false)
		}
	}
	return nil
}

func (c *roleChange) roleLimitError(role string, limit int32, minimum bool) error {
	if c.subject.ResourceType == "organization" && (role == "owner" || role == "admin" && !minimum) {
		return &OrganizationRoleLimitError{Role: role, Limit: limit, Minimum: minimum}
	}
	if minimum {
		return fmt.Errorf("at least %d holder(s) of %s required: %w", limit, role, domain.ErrInvalid)
	}
	return fmt.Errorf("%s: %w: %w", role, ErrMembershipRoleLimit, domain.ErrConflict)
}

// apply writes the difference, keeps the organisation's account admin aligned with its admins
// and owners, and records the committed receipt, the audit and the member fact in the same transaction.
func (c *roleChange) apply(ctx context.Context) error {
	ctx = credential.WithResourceParent(ctx, c.resource, c.subject.Parent) // an admin credential on a subspace then needs no lookup
	issuer := ActorFrom(ctx).Effective
	removed, added := roleNames(c.plan.removes), roleNames(c.plan.adds)
	ids := make([]uuid.UUID, len(c.plan.removes))
	for i, d := range c.plan.removes {
		ids[i] = *d.Credential
	}
	deleted, err := c.tx.Credentials().Revoke(ctx, append(ids, c.plan.expired...), nil)
	if err != nil {
		return err
	}
	c.deleted = append(c.deleted, deleted...)
	if c.action != setPlatformRoles && c.removeRole == "" {
		for _, role := range removed {
			dependents, err := c.repo.RevokeEntryDependents(ctx, c.target, c.resource, role)
			if err != nil {
				return err
			}
			c.deleted = append(c.deleted, dependents...)
		}
	}
	for _, role := range added {
		grant := &credential.Credential{ActorID: c.target, ResourceID: c.resource, Role: credential.Role(role), IssuedBy: &issuer}
		if err := c.tx.Credentials().Grant(ctx, grant); err != nil {
			return err
		}
	}
	if err := c.alignAccountAdmin(ctx, issuer); err != nil {
		return err
	}
	if err := c.alignAccountProgram(ctx, issuer, added, removed); err != nil {
		return err
	}
	// Admin notices the target can no longer read go too (#24). Only a change that deleted credentials can take GRANT
	// away, and the notices this rule keeps (source_privilege GRANT) are read through refs.organizations alone, so on any
	// other resource the statement would delete nothing: the check skips a no-op, it is not a rule of its own.
	// A notice intake that picked the target just before this commits can still store one: not a real race. Demotion and
	// intake are unsynchronized human actions, so that equals the demotion landing a moment later, and it causes no error:
	// the insert has no recipient FK, the unread counts read the same filtered inbox, and that read hides the row.
	if c.subject.ResourceType == "organization" && len(c.deleted) > 0 {
		if err := c.repo.DropUnreadableOrganizationNotices(ctx, c.target, c.resource); err != nil {
			return err
		}
	}
	return c.recordChange(ctx, added, removed)
}

// Each declared programme role sustains its plan (ENT-R02) while held.
func (c *roleChange) alignAccountProgram(ctx context.Context, issuer uuid.UUID, added, removed []string) error {
	// RoleChangeSubject projects account plans only for the platform.
	if c.subject.TargetType != "user" {
		return nil
	}
	affected := make(map[string]struct{})
	for _, role := range slices.Concat(added, removed) {
		affected[c.subject.AccountPlans[role]] = struct{}{}
	}
	delete(affected, "")
	if len(affected) == 0 {
		return nil
	}
	roles, err := c.repo.Roles(ctx, c.resource, c.target, nil)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(affected)) {
		state, err := c.repo.ReadAccountProgramPlan(ctx, c.target, name)
		desired := slices.ContainsFunc(roles, func(role RoleDeclaration) bool { return c.subject.AccountPlans[role.Role] == name })
		switch {
		case err != nil:
			return err
		case desired && len(state.Assignments) == 0:
			if state.Plan == nil {
				return fmt.Errorf("account plan %q: %w", name, domain.ErrUnavailable)
			}
			if _, err := c.repo.AssignPlan(ctx, AssignPlanInput{PlanID: *state.Plan, TargetID: state.Account, ActorID: &issuer}); err != nil {
				return err
			}
		case !desired:
			for _, assignment := range state.Assignments {
				if err := c.repo.RevokePlan(ctx, assignment); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (c *roleChange) recordChange(ctx context.Context, added, removed []string) error {
	if err := c.record(ctx, audit.OutcomeCommitted, map[string]any{"granted": added, "removed": removed, "revoked": c.receipt()}); err != nil {
		return err
	}
	if c.action == setPlatformRoles && len(added)+len(removed) != 0 {
		fact, err := notificationOutcome(ctx, "platform.role.changed.v1", c.target, []uuid.UUID{c.target}, nil,
			map[string]any{"added": added, "removed": removed})
		if err != nil {
			return err
		}
		return c.tx.Enqueue(ctx, []kind.OutboxEvent{fact})
	}
	if c.subject.EntryRole == "" || !slices.Contains(added, c.subject.EntryRole) {
		return nil
	}
	fact, err := memberJoinedFact(ctx, c.repo, c.resource, c.target, c.subject.ResourceType, added)
	if err != nil {
		return err
	}
	return c.tx.Enqueue(ctx, []kind.OutboxEvent{fact})
}

// record appends this change's audit entry with the detail, naming the owning platform role that authorised it.
func (c *roleChange) record(ctx context.Context, outcome audit.Outcome, detail map[string]any) error {
	role, err := c.tx.Audit().AuthorisingRole(ctx, &c.target, roleChangeOwners[c.subject.ResourceType]...)
	if err != nil {
		return err
	}
	detail["resource"], detail["actor"], detail["requested"] = c.resource, c.target, c.requested
	payload, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return c.tx.Audit().Append(ctx, &audit.Write{Category: c.category, Action: c.action, SubjectID: &c.target,
		InitiatorRole: role, Outcome: outcome, Payload: payload})
}

// receipt is what this intent's deletes returned among the sources.
func (c *roleChange) receipt() []HeldCredential {
	gone := make(map[uuid.UUID]bool, len(c.deleted))
	for _, id := range c.deleted {
		gone[id] = true
	}
	revoked := []HeldCredential{}
	for _, held := range c.sources {
		if gone[held.ID] {
			revoked = append(revoked, held)
		}
	}
	return revoked
}

// alignAccountAdmin mirrors legacy role.set.service.ts:831-846 and :1384-1386: an organisation's admins and owners
// hold admin on its account, and lose it with their last such role.
func (c *roleChange) alignAccountAdmin(ctx context.Context, issuer uuid.UUID) error {
	if len(c.subject.Accounts) == 0 {
		return nil
	}
	steward := func(role string) bool {
		return role == string(credential.RoleAdmin) || role == string(credential.RoleOwner)
	}
	before, after := slices.ContainsFunc(c.plan.held, steward), slices.ContainsFunc(c.requested, steward) // the requested set is the final set
	if before == after {
		return nil
	}
	account, admin := c.subject.Accounts[0], string(credential.RoleAdmin)
	roles, err := c.repo.Roles(ctx, account, c.target, []string{admin})
	if err != nil {
		return err
	}
	i := slices.IndexFunc(roles, func(d RoleDeclaration) bool { return d.Role == admin })
	switch {
	case i < 0 || after == roles[i].Held || after && !roles[i].Declared:
		return nil
	case after:
		return c.tx.Credentials().Grant(ctx, &credential.Credential{ActorID: c.target, ResourceID: account, Role: credential.RoleAdmin, IssuedBy: &issuer})
	default:
		deleted, err := c.tx.Credentials().Revoke(ctx, []uuid.UUID{*roles[i].Credential}, nil)
		c.deleted = append(c.deleted, deleted...)
		return err
	}
}

// memberJoinedFact is member.joined.v1 for a direct entry-role gain.
func memberJoinedFact(ctx context.Context, repo MembershipRoleRepository, resource, member uuid.UUID, resourceType string, roles []string) (kind.OutboxEvent, error) {
	actor := ActorFrom(ctx)
	attribution := map[string]uuid.UUID{"effective": actor.Effective, "member": member}
	actors := []uuid.UUID{actor.Effective}
	if actor.Requester != actor.Effective {
		attribution["initiator"] = actor.Requester
		actors = append(actors, actor.Requester)
	}
	if !slices.Contains(actors, member) {
		actors = append(actors, member)
	}
	facts, err := repo.ActorFacts(ctx, actors)
	if err != nil {
		return kind.OutboxEvent{}, err
	}
	payload, err := json.Marshal(map[string]any{"resource_id": resource, "resource_type": resourceType,
		"occurred_at": time.Now().UTC(), "origin": "direct", "roles": roles, "attribution": attribution,
		"refs": map[string][]uuid.UUID{"actors": actors, "subjects": {resource}}, "actor_facts": facts})
	return kind.OutboxEvent{Kind: "member.joined.v1", AggregateID: resource, Payload: payload}, err
}

// DirectCandidates is candidates(entry: DIRECT): the actors setRoles would give the role to directly, as the
// caller sees their faces, promoted first, then in (displayName, id) order, first per page. A caller holding none of the
// role's grant privileges is refused.
func (s *MembershipRoleService) DirectCandidates(ctx context.Context, input MembershipListInput, first int, after *string, selection SpaceSelection) (*MembershipList, error) {
	if ActorFrom(ctx).Anonymous {
		return nil, domain.ErrForbidden
	}
	if input.Role == nil || *input.Role == "" {
		return nil, domain.ErrInvalid
	}
	input, err := membershipListCursor(input, first, pageMax, after)
	if err != nil {
		return nil, err
	}
	rows, allowed, err := s.Candidates.DirectCandidates(ctx, input.Resource, *input.Role, input.ActorType, input.Terms)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(slices.Collect(maps.Values(allowed)), true) {
		return nil, domain.ErrForbidden
	}
	rows = assignableAfter(rows, allowed, input)
	page := &MembershipList{HasPrevious: after != nil, Headers: map[uuid.UUID]*NodeHeader{}}
	if len(rows) == 0 {
		return page, nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, c := range rows {
		ids[i] = c.ID
	}
	listing, err := s.Reader.ReadSubtreePage(ctx, SubtreeQuery{Actors: ids, Selection: selection}, nil, nil, len(ids))
	if err != nil {
		return nil, err
	}
	page.Headers = listing.Headers
	for _, c := range rows {
		if len(page.Members) > first {
			break
		}
		if listing.Headers.Actor(c.ID).FaceVisible() {
			page.Members = append(page.Members, MembershipMember{ActorID: c.ID, DisplayName: c.DisplayName, Unpromoted: c.Unpromoted})
		}
	}
	if page.HasNext = len(page.Members) > first; page.HasNext {
		page.Members = page.Members[:first]
	}
	return page, nil
}

// assignableAfter keeps the candidates setRoles would accept from this caller after the cursor, in page order.
func assignableAfter(rows []DirectCandidate, allowed map[AuthorizationPrivilege]bool, input MembershipListInput) []DirectCandidate {
	order := func(a, b DirectCandidate) int { // promoted first (legacy virtual.contributor.lookup.service.ts:205-208 at 77fb57b60)
		switch {
		case a.Unpromoted == b.Unpromoted:
			return cmp.Or(cmp.Compare(a.DisplayName, b.DisplayName), bytes.Compare(a.ID[:], b.ID[:]))
		case a.Unpromoted:
			return 1
		}
		return -1
	}
	rows = slices.DeleteFunc(rows, func(c DirectCandidate) bool {
		admitted := c.Active && c.Declared && c.Placement && c.EntryHeld && c.ParentHeld && !c.Held && allowed[c.GrantPrivilege]
		return !admitted || input.AfterID != nil && order(c, DirectCandidate{ID: *input.AfterID, DisplayName: *input.AfterName, Unpromoted: *input.AfterUnpromoted}) <= 0
	})
	slices.SortFunc(rows, order)
	return rows
}
