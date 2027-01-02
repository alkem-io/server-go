package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type membershipTx struct{ *transaction }

func (s *Store) WithMembership(ctx context.Context, fn func(context.Context, app.MembershipTx) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return fn(ctx, &membershipTx{&transaction{BoundStore: bound}})
	})
}

func (t *membershipTx) MembershipResource(ctx context.Context, id uuid.UUID) (app.MembershipResource, error) {
	return membershipResource(ctx, t.q, id)
}

func (t *membershipTx) DomainOrganizations(ctx context.Context, actor uuid.UUID, organization *uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	if organization != nil {
		ids = []uuid.UUID{*organization}
	}
	return membershipDomainOrganizations(ctx, t.q, actor, ids)
}

func (s *Store) MembershipResourceRead(ctx context.Context, id uuid.UUID) (app.MembershipResource, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.MembershipResource, error) {
		return membershipResource(ctx, bound.q, id)
	})
}

func membershipResource(ctx context.Context, q *sqlc.Queries, id uuid.UUID) (app.MembershipResource, error) {
	row, err := q.MembershipResource(ctx, id)
	if err != nil {
		return app.MembershipResource{}, mapErr(err)
	}
	return app.MembershipResource{ID: id, Parent: row.ParentID, Type: row.EntityType, ParentType: row.ParentType,
		EntryRole: row.EntryRole, InviteeRole: row.InviteeRole, DeclaredRoles: row.DeclaredRoles, Languages: row.Languages}, nil
}

func (t *membershipTx) EmailActors(ctx context.Context, emails []string) (map[string]uuid.UUID, error) {
	actors := map[string]uuid.UUID{}
	if len(emails) == 0 {
		return actors, nil
	}
	rows, err := t.q.MembershipEmailActors(ctx, emails)
	for _, row := range rows {
		actors[row.Email] = row.ID
	}
	return actors, mapErr(err)
}

func (t *membershipTx) InviteTargets(ctx context.Context, res app.MembershipResource, actors []uuid.UUID, emails []string) ([]app.InviteTarget, error) {
	return inviteTargets(ctx, t.q, res, actors, emails)
}

func inviteTargets(ctx context.Context, q *sqlc.Queries, res app.MembershipResource, actors []uuid.UUID, emails []string) ([]app.InviteTarget, error) {
	rows, err := q.MembershipInviteTargets(ctx, sqlc.MembershipInviteTargetsParams{
		Resource: res.ID, EntryRole: res.EntryRole, Parent: res.Parent, Actors: append([]uuid.UUID{}, actors...), Emails: append([]string{}, emails...),
	})
	if err != nil {
		return nil, mapErr(err)
	}
	if len(rows) != len(actors)+len(emails) {
		return nil, fmt.Errorf("invite targets: %d rows for %d addresses", len(rows), len(actors)+len(emails))
	}
	targets := make([]app.InviteTarget, len(rows))
	for i, row := range rows {
		target := app.InviteTarget{ActorType: row.ActorType, Active: row.Active, Member: row.Member, ParentMember: row.ParentMember,
			Invited: row.Invited, Applied: row.Applied, AcceptsSpaceInvitations: row.AcceptsSpaceInvitations, HasAdmin: row.HasAdmin,
			SameAccount: row.SameAccount}
		if i < len(actors) {
			target.Actor = &actors[i]
		} else {
			target.Email = &emails[i-len(actors)]
		}
		targets[i] = target
	}
	return targets, nil
}

func (t *membershipTx) InviteRules(ctx context.Context, resource uuid.UUID, types, roles []string) (map[string]map[string]app.InviteRule, error) {
	return inviteRules(ctx, t.q, resource, types, roles)
}

func inviteRules(ctx context.Context, q *sqlc.Queries, resource uuid.UUID, types, roles []string) (map[string]map[string]app.InviteRule, error) {
	rows, err := q.MembershipInviteRules(ctx, sqlc.MembershipInviteRulesParams{ActorTypes: types, Roles: roles, Resource: resource})
	if err != nil {
		return nil, mapErr(err)
	}
	rules := map[string]map[string]app.InviteRule{}
	for _, row := range rows {
		if rules[row.ActorType] == nil {
			rules[row.ActorType] = map[string]app.InviteRule{}
		}
		rules[row.ActorType][row.Role] = app.InviteRule{Invitable: row.Invitable, MaxHolders: row.MaxHolders,
			CapacityOutcome: row.CapacityOutcome, TargetBinding: row.TargetBinding, DirectGrant: row.DirectGrant, Usage: row.Usage}
	}
	return rules, nil
}

func (t *membershipTx) Entitled(ctx context.Context, space uuid.UUID, entitlement string) (bool, error) {
	ok, err := t.q.MembershipEntitled(ctx, sqlc.MembershipEntitledParams{Space: space, Entitlement: entitlement})
	return ok, mapErr(err)
}

// AdmitMessageBudgets admits one intent against every budget counting its message kind on one clock, interval
// claims before fixed-epoch pools, each in id order; a refusal rolls back the
// whole intent, the interval claim included.
func (t *membershipTx) AdmitMessageBudgets(ctx context.Context, kind string, actor, resource uuid.UUID, recipient *string, units int) error {
	budgets, err := t.q.MessageBudgets(ctx, kind)
	if err != nil {
		return mapErr(err)
	}
	now, err := t.q.MessageBudgetClock(ctx)
	if err != nil {
		return mapErr(err)
	}
	for _, budget := range budgets {
		if err := t.admitBudget(ctx, budget, now, map[string]uuid.UUID{"actor": actor, "resource": resource,
			"recipient": app.RecipientScope(resource, recipient)}, units); err != nil {
			return err
		}
	}
	return nil
}

func (t *membershipTx) admitBudget(ctx context.Context, budget sqlc.MessageBudgetsRow, now time.Time, scopes map[string]uuid.UUID, units int) error {
	scope := scopes[budget.Scope]
	if scope == uuid.Nil || budget.Seconds <= 0 {
		return fmt.Errorf("message budget %s: unsupported declaration or recipient", budget.BudgetID)
	}
	if budget.BudgetLimit < 0 {
		return nil
	}
	if budget.WindowKind == "min_interval" {
		claimed, err := t.q.ClaimMessageInterval(ctx, sqlc.ClaimMessageIntervalParams{BudgetID: budget.BudgetID, ScopeID: scope,
			Sentinel: budget.Sentinel, Now: now, Seconds: budget.Seconds})
		if err == nil && claimed == 0 {
			err = fmt.Errorf("%s: %w", budget.BudgetID, app.ErrResendTooSoon)
		}
		return mapErr(err)
	}
	window := time.Duration(budget.Seconds) * time.Second
	claimed, err := t.q.ClaimMessageBudget(ctx, sqlc.ClaimMessageBudgetParams{BudgetID: budget.BudgetID, ScopeID: scope,
		WindowStart: now.Truncate(window), Units: int64(units), BudgetLimit: budget.BudgetLimit})
	if err == nil && (claimed == 0 || int64(units) > budget.BudgetLimit) {
		err = fmt.Errorf("%s: %w", budget.BudgetID, app.ErrMessageBudget)
	}
	return mapErr(err)
}

func (t *membershipTx) ClaimVerifiedEmailInvitations(ctx context.Context, actor uuid.UUID) ([]app.ClaimedEmailInvitation, error) {
	rows, err := t.q.ClaimVerifiedEmailInvitations(ctx, actor)
	if err != nil || len(rows) == 0 {
		return nil, mapErr(err)
	}
	ids := make([]uuid.UUID, 0, len(rows))
	offers := make(map[uuid.UUID]sqlc.ClaimVerifiedEmailInvitationsRow, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		offers[row.ID] = row
	}
	requests, err := membershipRequests(ctx, t.q, sqlc.MembershipRequestRowsParams{Ids: ids})
	if err != nil {
		return nil, err
	}
	claims := make([]app.ClaimedEmailInvitation, 0, len(requests))
	for _, request := range requests {
		offer := offers[request.ID]
		claims = append(claims, app.ClaimedEmailInvitation{MembershipRequestRecord: request,
			Offerer: offer.InitiatorID, OffererRole: audit.InitiatorRole(offer.InitiatorRole)})
	}
	return claims, nil
}

func (t *membershipTx) SeedInvitationLanguage(ctx context.Context, actor uuid.UUID, language string) error {
	return mapErr(t.q.SeedInvitationLanguage(ctx, sqlc.SeedInvitationLanguageParams{
		Actor: actor, Author: app.VerdictActor(ctx), Language: language,
	}))
}

func (t *membershipTx) ApplicationForm(ctx context.Context, resource, actor uuid.UUID) (app.ApplicationForm, error) {
	row, err := t.q.MembershipApplicationForm(ctx, sqlc.MembershipApplicationFormParams{Resource: resource, Actor: actor})
	return app.ApplicationForm{Value: row.Value, MessageMaxLength: row.MessageMaxLength}, mapErr(err)
}

func (t *membershipTx) ValidateApplicationAnswers(value json.RawMessage) (json.RawMessage, error) {
	return t.Schemas().Normalize("core", "membership_answers", value)
}

func (t *membershipTx) CreateRequest(ctx context.Context, in app.NewMembershipRequest) error {
	var author *uuid.UUID
	if in.Author != uuid.Nil {
		author = &in.Author
	}
	if err := t.q.CreateMembershipRequest(ctx, sqlc.CreateMembershipRequestParams{ID: in.ID, Resource: in.Resource,
		Kind: sqlc.AuthzEntityKind(in.Kind), Actor: in.Actor, Email: in.Email, Roles: in.Roles, Message: in.Message,
		Answers: in.Answers, Language: in.Language, Author: author, InvitedToParent: in.InvitedToParent}); err != nil {
		return mapErr(err)
	}
	return t.referenceRequestFiles(ctx, in.ID, in.Message, in.Answers)
}

func (t *membershipTx) referenceRequestFiles(ctx context.Context, request uuid.UUID, message *string, snapshot json.RawMessage) error {
	original := append([]string{string(snapshot)}, texts(message)...)
	owned, err := t.ownFileTexts(ctx, request, original)
	if err != nil || slices.Equal(original, owned) {
		return err
	}
	var answer json.RawMessage
	if snapshot != nil {
		answer = json.RawMessage(owned[0])
	}
	if message != nil {
		message = &owned[1]
	}
	return mapErr(t.q.SaveMembershipRequestText(ctx, sqlc.SaveMembershipRequestTextParams{
		Request: request, Answers: answer, Message: message,
	}))
}

func (t *membershipTx) Request(ctx context.Context, id uuid.UUID) (*app.MembershipRequestRecord, error) {
	records, err := membershipRequests(ctx, t.q, sqlc.MembershipRequestRowsParams{Ids: []uuid.UUID{id}})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("membership request %s: %w", id, domain.ErrNotFound)
	}
	return records[0], nil
}

func (s *Store) MembershipRequestRecords(ctx context.Context, ids []uuid.UUID) ([]*app.MembershipRequestRecord, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]*app.MembershipRequestRecord, error) {
		return membershipRequests(ctx, bound.q, sqlc.MembershipRequestRowsParams{Ids: ids})
	})
}

func (s *Store) MembershipRequestTransitions(ctx context.Context, kinds []string) (map[string][]app.RequestTransition, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[string][]app.RequestTransition, error) {
		return requestTransitions(ctx, bound.q, kinds)
	})
}

func (t *membershipTx) RequestTransitions(ctx context.Context, kinds []string) (map[string][]app.RequestTransition, error) {
	return requestTransitions(ctx, t.q, kinds)
}

func requestTransitions(ctx context.Context, q *sqlc.Queries, kinds []string) (map[string][]app.RequestTransition, error) {
	rows, err := q.MembershipTransitions(ctx, kinds)
	if err != nil {
		return nil, mapErr(err)
	}
	machines := make(map[string][]app.RequestTransition, len(kinds))
	for _, row := range rows {
		machines[row.Kind] = append(machines[row.Kind], app.RequestTransition{From: row.FromState, Event: row.Event, To: row.ToState, Privilege: row.Privilege})
	}
	return machines, nil
}

func membershipRequests(ctx context.Context, q *sqlc.Queries, params sqlc.MembershipRequestRowsParams) ([]*app.MembershipRequestRecord, error) {
	rows, err := q.MembershipRequestRows(ctx, params)
	if err != nil {
		return nil, mapErr(err)
	}
	records := make([]*app.MembershipRequestRecord, 0, len(rows))
	for _, row := range rows {
		record, err := membershipRequestRecord(row)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

func membershipRequestRecord(row sqlc.MembershipRequestRowsRow) (*app.MembershipRequestRecord, error) {
	record := &app.MembershipRequestRecord{ID: row.ID, Resource: row.Resource, ResourceType: row.ResourceType, Kind: row.Kind,
		State: row.State, Actor: row.ActorID, Email: row.Email, Roles: row.Roles, InvitedToParent: row.InvitedToParent,
		CreatedBy: row.CreatedBy, Message: row.Message, Language: row.Language, Answers: row.Answers, ProfileCreated: row.ProfileCreated, Expired: row.Expired,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, DecidedBy: row.DecidedBy, DecidedAt: row.DecidedAt}
	if err := json.Unmarshal(row.WithheldRoles, &record.WithheldRoles); err != nil {
		return nil, fmt.Errorf("request %s withheld roles: %w", row.ID, err)
	}
	return record, nil
}

func (t *membershipTx) SetRequestState(ctx context.Context, id uuid.UUID, from, state string, decidedBy *uuid.UUID, withheld []byte) error {
	rows, err := t.q.SetMembershipRequestState(ctx, sqlc.SetMembershipRequestStateParams{State: state, DecidedBy: decidedBy, Withheld: withheld, ID: id, FromState: from})
	if err != nil {
		return mapErr(err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("request %s moved from %q: %w", id, from, domain.ErrConflict)
	}
	for _, row := range rows {
		t.recordInvitedSpace(row.Resource, row.AccountInvitation)
	}
	return nil
}

func (t *membershipTx) MissingAncestors(ctx context.Context, resource, actor uuid.UUID, entryRole string, requireOpen bool) ([]uuid.UUID, error) {
	rows, err := t.q.MembershipMissingAncestors(ctx, sqlc.MembershipMissingAncestorsParams{Resource: resource, Actor: actor, EntryRole: entryRole})
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		if requireOpen && !row.Open {
			return nil, fmt.Errorf("joining requires membership on the parent: %w", domain.ErrInvalid)
		}
		ids[i] = row.ID
	}
	return ids, mapErr(err)
}

// RefusedJoinTargets demands the actor's own JOIN on each parent, and each of its ancestor spaces, it is not a member of,
// for a self-join of any child of the parent; one statement, with its evaluator call, for all distinct parents. It is the
// ancestor arm of the standing statement with no face scoped, the one the page flags read with the standing.
func (s *BoundStore) RefusedJoinTargets(ctx context.Context, actor uuid.UUID, parents []uuid.UUID) (map[uuid.UUID][]uuid.UUID, map[uuid.UUID]bool, error) {
	_, steps, err := readStanding(ctx, s.q, sqlc.ViewerOpenRequestsParams{Viewer: actor, ScopeIds: []uuid.UUID{}, JoinParents: parents})
	if err != nil {
		return nil, nil, err
	}
	missing := map[uuid.UUID][]uuid.UUID{}
	for _, step := range steps {
		missing[step.parent] = append(missing[step.parent], step.ancestor)
	}
	return missing, refusedParents(steps), nil
}

func (s *Store) MembershipJoinPreview(ctx context.Context, space *app.NodeHeader, actor uuid.UUID) ([]app.MembershipJoinStep, bool, error) {
	refused := false
	path, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.MembershipJoinStep, error) {
		rows, err := bound.q.MembershipJoinPreview(ctx, sqlc.MembershipJoinPreviewParams{Resource: space.ID, Actor: actor})
		if err != nil {
			return nil, mapErr(err)
		}
		// rows run top-down to the space itself, so a placement before the last row is an ancestor the join would add;
		// the face's can.join, when the request read it, already carries the ancestor check
		if i := slices.IndexFunc(rows, func(row sqlc.MembershipJoinPreviewRow) bool { return row.Placement }); i >= 0 && i < len(rows)-1 {
			joins, read := space.Details.ReadFieldVerdicts["can.join"]
			if !read {
				_, denied, err := bound.RefusedJoinTargets(ctx, actor, []uuid.UUID{*space.ParentID})
				if err != nil {
					return nil, err
				}
				joins = !denied[*space.ParentID]
			}
			refused = !joins
		}
		path := make([]app.MembershipJoinStep, len(rows))
		for i, row := range rows {
			path[i] = app.MembershipJoinStep{
				Handle: row.Handle, DisplayName: row.DisplayName, Placement: row.Placement,
				Invited: row.Invited, Admits: row.Admits,
				Capacity: app.MembershipRoleUsage{Limit: row.MaxHolders, Limited: row.Limited, Usage: row.Usage},
			}
		}
		return path, nil
	})
	return path, refused, err
}

func (t *transaction) RoleCapacity(ctx context.Context, actor, request uuid.UUID, role string, placements []app.MembershipPlacement) (map[uuid.UUID]app.MembershipRoleUsage, error) {
	resources, modes := make([]uuid.UUID, len(placements)), make([]string, len(placements))
	for i, placement := range placements {
		resources[i], modes[i] = placement.Resource, placement.Mode
	}
	rows, err := t.q.RoleCapacity(ctx, sqlc.RoleCapacityParams{Resources: resources, Modes: modes, Role: role, Actor: actor, Request: request})
	usage := make(map[uuid.UUID]app.MembershipRoleUsage, len(rows))
	for _, row := range rows {
		usage[row.ID] = app.MembershipRoleUsage{Limit: row.MaxHolders, Limited: row.Limited, Usage: row.Usage}
	}
	return usage, mapErr(err)
}

func (t *membershipTx) HeldRoles(ctx context.Context, actor, resource uuid.UUID) ([]string, error) {
	roles, err := t.q.HeldRoles(ctx, sqlc.HeldRolesParams{Actor: actor, Resource: resource})
	return roles, mapErr(err)
}

func (t *membershipTx) RetireRequestGrants(ctx context.Context, request uuid.UUID) error {
	_, err := t.Credentials().Revoke(ctx, nil, &request)
	return err
}

// MembershipRequestsPage reads one keyed page of the requests the caller may READ under its key in app.CollectPage
// rounds, its first in.First and whether one follows them, the key's admission and, when in.Total asks for it, the
// readable total in its own statement.
func (s *Store) MembershipRequestsPage(ctx context.Context, in app.RequestPageInput) (bool, int, []uuid.UUID, bool, error) {
	admitted, total, hasNext := false, 0, false
	page, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page []uuid.UUID, err error) {
		params := sqlc.MembershipRequestsPageParams{State: in.State, Resource: in.Resource, Actor: in.Actor,
			AfterCreated: in.AfterCreated, AfterID: in.AfterID}
		page, hasNext, err = app.CollectPage(ctx, in.First, func(ctx context.Context, span int) (read app.RoundRead[uuid.UUID], err error) {
			params.Span = int32(span) // #nosec G115 -- a span is the page size plus one, doubled after each full round.
			rows, err := bound.q.MembershipRequestsPage(ctx, params)
			if admitted = err == nil && len(rows) != 0 && rows[0].Admitted; !admitted {
				return read, err
			}
			return app.SpanRead(rows, func(r sqlc.MembershipRequestsPageRow) bool { return r.Readable },
				func(r sqlc.MembershipRequestsPageRow) uuid.UUID { return *r.ID },
				func(r sqlc.MembershipRequestsPageRow) { params.AfterCreated, params.AfterID = r.CreatedAt, r.ID }), nil
		})
		if err != nil || !admitted || !in.Total {
			return page, err
		}
		n, err := bound.q.MembershipRequestsTotal(ctx, sqlc.MembershipRequestsTotalParams{State: in.State, Resource: in.Resource, Actor: in.Actor})
		total = int(n)
		return page, err
	})
	return admitted, total, page, hasNext, mapErr(err)
}

func (s *Store) ViewerPendingRequests(ctx context.Context, viewer uuid.UUID, email *string) ([]*app.MembershipRequestRecord, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]*app.MembershipRequestRecord, error) {
		return membershipRequests(ctx, bound.q, sqlc.MembershipRequestRowsParams{Viewer: &viewer, Email: email})
	})
}

func (s *Store) MembershipRequestDecisions(ctx context.Context, demands []app.AuthorizationDemand) ([]app.AuthorizationDecision, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.AuthorizationDecision, error) {
		return bound.EvaluateAuthorization(ctx, demands, false)
	})
}

func (s *Store) MembershipJoiningSpaces(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]app.JoiningSpace, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.JoiningSpace, error) {
		rows, err := bound.q.MembershipJoiningSpaces(ctx, ids)
		if err != nil {
			return nil, mapErr(err)
		}
		joining := map[uuid.UUID][]app.JoiningSpace{}
		route := map[uuid.UUID][]string{}
		for _, row := range rows {
			parts := app.SpaceRouteParts(route[row.Request], row.Handle)
			route[row.Request] = parts
			if row.Joining {
				joining[row.Request] = append(joining[row.Request], app.JoiningSpace{DisplayName: row.DisplayName, Path: parts})
			}
		}
		return joining, nil
	})
}

// InviteCandidates is one directory chunk with the facts and declarations its invite outcomes read.
func (s *Store) InviteCandidates(ctx context.Context, res app.MembershipResource, role string, in app.MembershipListInput, limit int32) (*app.InviteCandidateChunk, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.InviteCandidateChunk, error) {
		var kinds []string
		for kind, invitee := range s.registry.inviteeTypes {
			if invitee && (in.ActorType == nil || *in.ActorType == kind) {
				kinds = append(kinds, kind)
			}
		}
		rows, err := bound.q.MembershipInviteDirectory(ctx, sqlc.MembershipInviteDirectoryParams{EntryRole: res.EntryRole, Resource: res.ID,
			Role: role, ActorKinds: kinds, Terms: in.Terms, AfterUnpromoted: in.AfterUnpromoted, AfterName: in.AfterName,
			AfterID: in.AfterID, PageSize: limit})
		if err != nil {
			return nil, mapErr(err)
		}
		chunk := &app.InviteCandidateChunk{Members: make([]app.MembershipMember, len(rows)), Targets: make([]app.InviteTarget, len(rows))}
		types := []string{"user"}
		for i, row := range rows {
			chunk.Members[i] = app.MembershipMember{ActorID: row.ID, DisplayName: row.DisplayName, Unpromoted: row.Unpromoted}
			chunk.Targets[i] = app.InviteTarget{Actor: &chunk.Members[i].ActorID, ActorType: row.ActorType, Active: true,
				ParentMember: row.ParentMember, Invited: row.Invited, Applied: row.Applied,
				AcceptsSpaceInvitations: row.AcceptsSpaceInvitations, HasAdmin: row.HasAdmin, SameAccount: row.SameAccount}
			if !slices.Contains(types, row.ActorType) {
				types = append(types, row.ActorType)
			}
		}
		chunk.Rules, err = inviteRules(ctx, bound.q, res.ID, types, []string{res.EntryRole, role})
		return chunk, err
	})
}

func (s *Store) ViewerOpenRequests(ctx context.Context, viewer uuid.UUID) (*app.ViewerOpenRequests, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.ViewerOpenRequests, error) {
		return readViewerOpenRequests(ctx, bound.q, sqlc.ViewerOpenRequestsParams{Viewer: viewer})
	})
}

func readViewerOpenRequests(ctx context.Context, q *sqlc.Queries, params sqlc.ViewerOpenRequestsParams) (*app.ViewerOpenRequests, error) {
	open, _, err := readStanding(ctx, q, params)
	return open, err
}

// joinStep is one row of the self-join's ancestor check: a parent, an ancestor space of it (or the parent itself) where the viewer
// holds no live entry role, and whether the viewer's own JOIN is allowed on it.
type joinStep struct {
	parent, ancestor uuid.UUID
	allowed          bool
}

// readStanding is one run of the standing statement: the viewer's open requests and held roles and, when parents were passed,
// the rows of the ancestor check for them, top-down.
func readStanding(ctx context.Context, q *sqlc.Queries, params sqlc.ViewerOpenRequestsParams) (*app.ViewerOpenRequests, []joinStep, error) {
	rows, err := q.ViewerOpenRequests(ctx, params)
	if err != nil {
		return nil, nil, mapErr(err)
	}
	open := &app.ViewerOpenRequests{Kinds: map[uuid.UUID]string{}, IDs: map[uuid.UUID]uuid.UUID{},
		EntryRoles: map[uuid.UUID]string{}, Roles: map[uuid.UUID][]string{}, Summaries: map[uuid.UUID]*app.MembershipRequestRecord{}}
	var steps []joinStep
	for _, row := range rows {
		if row.JoinParent != nil && row.JoinAncestor != nil {
			steps = append(steps, joinStep{parent: *row.JoinParent, ancestor: *row.JoinAncestor, allowed: row.JoinAllowed != nil && *row.JoinAllowed})
			continue
		}
		if params.ScopeID == nil && params.ScopeIds == nil {
			open.EntryRole = row.EntryRole
		}
		if row.Resource == uuid.Nil {
			continue
		}
		id := row.Resource
		open.EntryRoles[id], open.Roles[id] = row.EntryRole, row.HeldRoles
		if row.ID != nil {
			open.IDs[id], open.Kinds[id] = *row.ID, row.Kind
		}
		if row.Readable {
			open.Summaries[id] = requestSummary(row, id)
		}
	}
	return open, steps, nil
}

// refusedParents are the parents with a denied JOIN verdict on one of the spaces a self-join through them would also join.
func refusedParents(steps []joinStep) map[uuid.UUID]bool {
	refused := map[uuid.UUID]bool{}
	for _, step := range steps {
		refused[step.parent] = refused[step.parent] || !step.allowed
	}
	return refused
}

func requestSummary(row sqlc.ViewerOpenRequestsRow, resource uuid.UUID) *app.MembershipRequestRecord {
	record := &app.MembershipRequestRecord{ID: *row.ID, Resource: resource, Kind: row.Kind, Message: row.Message, Roles: row.RequestRoles}
	if row.State != nil {
		record.State = *row.State
	}
	if row.CreatedAt != nil {
		record.CreatedAt = *row.CreatedAt
	}
	if row.CreatedBy != nil {
		record.CreatedBy = *row.CreatedBy
	}
	return record
}

type selectedPageMembership struct {
	root     uuid.UUID
	scope    app.SpaceSelection
	open     *app.ViewerOpenRequests
	rootRead bool // the read named the root: only then does it say what the viewer's standing on the root is
}

func pageMembershipRows(ctx context.Context, bound *BoundStore, query app.SubtreeQuery, page *sqlc.ReadSubtreePageParams) (selectedPageMembership, error) {
	scope := query.Selection
	actorStanding := slices.Contains(scope.ActorFields, "membership")
	point := query.Root != uuid.Nil && query.MaxDepth == 0 && query.IncludeRoot
	// The page's own read of the viewer's open requests is for what must be known before the page is read: the actor faces a
	// membership selection scopes and the creators of the request a point page selects. The standing of every other face the
	// document asks about is read once, by the keyed read after the page (heldFaces).
	if !actorStanding && (!point || scope.MembershipRequestFields == nil) {
		return selectedPageMembership{}, nil
	}
	selected := selectedPageMembership{root: query.Root, scope: scope, open: &app.ViewerOpenRequests{}, rootRead: !actorStanding || point}
	if app.ActorFrom(ctx).Anonymous {
		return selected, nil // an anonymous viewer stands nowhere
	}
	page.ParentMembershipStatus = scope.MembershipStatus
	params := sqlc.ViewerOpenRequestsParams{
		Viewer: app.VerdictActor(ctx), ScopeID: &query.Root, WithParent: scope.MembershipStatus, Fields: scope.MembershipRequestFields,
	}
	if actorStanding {
		params.ScopeIds = slices.Concat(query.Actors, query.IDs)
		if point {
			params.ScopeIds = append(params.ScopeIds, query.Root)
		}
		if len(params.ScopeIds) == 0 {
			return selectedPageMembership{}, nil // nothing was read: the document's keyed read gives every face its standing
		}
	}
	if scope.MembershipRequestFields != nil {
		params.SummaryPrivilege = sqlc.NullAuthzPrivilege{AuthzPrivilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String()), Valid: true}
	}
	open, err := readViewerOpenRequests(ctx, bound.q, params)
	if err != nil {
		return selected, fmt.Errorf("page membership: %w", err)
	}
	selected.open = open
	for _, summary := range open.Summaries {
		if summary.CreatedBy != uuid.Nil {
			page.Actors = append(page.Actors, summary.CreatedBy)
		}
	}
	return selected, nil
}

func (selected selectedPageMembership) apply(headers app.BootDocument) {
	if selected.open == nil {
		return
	}
	if slices.Contains(selected.scope.ActorFields, "membership") {
		for id, roles := range selected.open.Roles {
			if face := headers.Actor(id); face.FaceVisible() && face.CanReadField("membership.status") {
				face.Details.Roles = roles
				face.Details.PageMembership = selected.standing(face, selected.scope.MembershipRequestFields != nil)
			}
		}
	}
	root := headers[selected.root]
	if root == nil {
		return
	}
	// The viewer's standing is about the viewer, not the face's content: a face the disclosure rule hides carries it too,
	// and the field gate still decides what renders.
	if !root.Details.IsActor && selected.scope.MembershipStatus && selected.rootRead {
		root.Details.PageMembership = selected.standing(root, selected.scope.MembershipRequestFields != nil)
	}
	if !root.FaceVisible() {
		return
	}
	if selected.scope.MembershipStatus && root.ParentID != nil {
		if parent := headers[*root.ParentID]; parent != nil {
			parent.Details.PageMembership = selected.standing(parent, false)
		}
	}
}

func (selected selectedPageMembership) standing(space *app.NodeHeader, request bool) *app.PageMembership {
	return &app.PageMembership{Status: selected.open.Standing(space.ID, space.Details.Roles),
		RequestSelected: request, Request: selected.open.Summaries[space.ID], RequestID: selected.open.IDs[space.ID]}
}

func membershipDomainOrganizations(ctx context.Context, q *sqlc.Queries, actor uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	matches, err := q.MembershipDomainOrganizations(ctx, sqlc.MembershipDomainOrganizationsParams{Actor: actor, Organizations: ids})
	return matches, mapErr(err)
}

// standingDocument is a document a read scope loaded, whose selection asks the viewer's standing.
type standingDocument struct {
	headers   app.BootDocument
	selection app.SpaceSelection
}

// readJoinFlags reads the viewer's standing once, for every space face of the documents a read scope loaded, keyed by the face
// ids, carries it on each, and keeps the selected can.join and can.apply only where the viewer may still take the action. A face
// the viewer already stands on (the entry role held, or an open application or a pending invitation of its own) offers neither,
// because the calls behind them refuse. A subspace's join also needs the self-join's ancestor check, which siblings share
// through their parent, and an organization's join the verified-domain rule.
func readJoinFlags(ctx context.Context, bound *BoundStore, documents []standingDocument) error {
	var faces []*app.NodeHeader
	for _, document := range documents {
		for _, face := range standingFaces(document.headers, document.selection) {
			if !slices.Contains(faces, face) {
				faces = append(faces, face)
			}
		}
	}
	if len(faces) == 0 {
		return nil
	}
	held, refused, err := bound.standing(ctx, faces)
	if err != nil {
		return err
	}
	joinable, err := bound.organizationJoins(ctx, faces, held)
	if err != nil {
		return err
	}
	for _, face := range faces {
		narrowJoinFlags(face, held[face.ID], slices.Contains(joinable, face.ID), refused)
	}
	return nil
}

// standingFaces are the faces whose standing the document reads when some face of it selects the viewer's standing: every space
// face the document resolved, wherever it sits (a page row, an ancestor, a child, a space a post lists, an account's hosted
// space), and the actor faces that select their membership, an organization's among them when the document holds it as a
// node as well and nests its actor face. Nothing counts levels from a face: a face is read by its id, or not at all when
// nothing asks.
func standingFaces(headers app.BootDocument, selection app.SpaceSelection) []*app.NodeHeader {
	actors := slices.Contains(selection.ActorFields, "membership")
	var faces []*app.NodeHeader
	for _, face := range headers {
		switch {
		case face.Details.IsActor:
			if actors && joinFlagFace(face) {
				faces = append(faces, face)
			}
		case selection.AsksSpaceStanding() && face.Type == "space":
			faces = append(faces, face)
		}
		// an organization read as a resource and as an actor in the same page holds its actor face in its node's details
		if nested := face.Details.ActorFace; actors && nested != nil && nested != face && nested.Type == "organization" && joinFlagFace(nested) {
			faces = append(faces, nested)
		}
	}
	return faces
}

// organizationJoins runs the verified-domain rule for the organizations that are still offered join.
func (s *BoundStore) organizationJoins(ctx context.Context, faces []*app.NodeHeader, held map[uuid.UUID]bool) ([]uuid.UUID, error) {
	var organizations []uuid.UUID
	for _, face := range faces {
		if face.Type == "organization" && !held[face.ID] && face.Details.ReadFieldVerdicts["can.join"] && !slices.Contains(organizations, face.ID) {
			organizations = append(organizations, face.ID)
		}
	}
	if len(organizations) == 0 || app.ActorFrom(ctx).Anonymous { // an anonymous viewer has no address to match
		return nil, nil
	}
	return membershipDomainOrganizations(ctx, s.q, app.VerdictActor(ctx), organizations)
}

func subspace(face *app.NodeHeader) bool {
	return face.Details.Depth == nil || *face.Details.Depth > 0
}

// narrowJoinFlags applies what the page found to one face's selected flags.
func narrowJoinFlags(face *app.NodeHeader, held, joinable bool, refused map[uuid.UUID]bool) {
	verdicts := face.Details.ReadFieldVerdicts
	if face.Type == "organization" {
		face.Details.CanJoinActor = joinable
		face.Details.CanApplyActor = face.Details.CanApplyActor && !held
		return
	}
	if verdicts["can.join"] {
		verdicts["can.join"] = (!subspace(face) || !refused[*face.ParentID]) && !held
	}
	if verdicts["can.apply"] && held {
		verdicts["can.apply"] = false
	}
}

// joinFlagFace is a face that carries join and apply flags: a space, or an organization the viewer may see.
func joinFlagFace(face *app.NodeHeader) bool {
	return face.Type == "space" || face.Type == "organization" && face.Details.IsActor && face.FaceVisible()
}

// standing says which faces the viewer already stands on, by the one definition of standing (ViewerOpenRequests' Standing, the
// same as membership { status }), and which subspaces' parents refuse the self-join's ancestor check. A face that already carries
// its standing, which the page read before its statement for the request a point page selects and for the actor faces a
// membership selection scoped, takes it from there. The others come from one read of the viewer's open requests and held roles
// keyed on their ids, and each face then carries the standing, with its open request's id; an actor face carries the roles too.
// A document that offers join on subspaces passes their parents to the same statement, so the ancestor check and its JOIN
// verdicts come with the standing and the document costs no statement for them; one that asks no join flag passes none, and the
// statement is the standing read alone. An anonymous viewer stands nowhere.
func (s *BoundStore) standing(ctx context.Context, faces []*app.NodeHeader) (held, refused map[uuid.UUID]bool, err error) {
	anonymous := app.ActorFrom(ctx).Anonymous
	held = map[uuid.UUID]bool{}
	var unread []*app.NodeHeader
	var parents []uuid.UUID
	for _, face := range faces {
		switch carried := face.Details.PageMembership; {
		case anonymous:
		case carried != nil:
			held[face.ID] = carried.Status != "NONE"
		default:
			unread = append(unread, face)
		}
		// a face the viewer stands on is offered no join, so its parent is not checked; one whose standing is unknown or none is
		if !held[face.ID] && face.Type != "organization" && subspace(face) && face.Details.ReadFieldVerdicts["can.join"] && !slices.Contains(parents, *face.ParentID) {
			parents = append(parents, *face.ParentID)
		}
	}
	if len(unread)+len(parents) == 0 {
		return held, nil, nil
	}
	kinds := map[uuid.UUID]string{} // the faces know their types: the read looks none up
	for _, face := range unread {
		kinds[face.ID] = face.Type
	}
	ids, types := make([]uuid.UUID, 0, len(kinds)), make([]string, 0, len(kinds)) // empty, not nil: a nil scope would read every request
	for id, kind := range kinds {
		ids, types = append(ids, id), append(types, kind)
	}
	open, steps, err := readStanding(ctx, s.q, sqlc.ViewerOpenRequestsParams{Viewer: app.VerdictActor(ctx), ScopeIds: ids, ScopeTypes: types, JoinParents: parents})
	if err != nil {
		return nil, nil, fmt.Errorf("join flags: %w", err)
	}
	for _, face := range unread {
		status := open.Standing(face.ID, open.Roles[face.ID])
		held[face.ID] = status != "NONE"
		face.Details.PageMembership = &app.PageMembership{Status: status, RequestID: open.IDs[face.ID]}
		if face.Details.IsActor {
			face.Details.Roles = open.Roles[face.ID]
		}
	}
	return held, refusedParents(steps), nil
}
