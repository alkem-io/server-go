package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
	if rows == 0 {
		return fmt.Errorf("request %s moved from %q: %w", id, from, domain.ErrConflict)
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
// for a self-join of any child of the parent; one statement, with its evaluator call, for all distinct parents.
func (s *BoundStore) RefusedJoinTargets(ctx context.Context, actor uuid.UUID, parents []uuid.UUID) (map[uuid.UUID][]uuid.UUID, map[uuid.UUID]bool, error) {
	rows, err := s.q.MembershipJoinAncestors(ctx, sqlc.MembershipJoinAncestorsParams{Parents: parents, Actor: actor})
	if err != nil {
		return nil, nil, mapErr(err)
	}
	missing, refused := map[uuid.UUID][]uuid.UUID{}, map[uuid.UUID]bool{}
	for _, row := range rows {
		missing[row.Parent] = append(missing[row.Parent], row.Ancestor)
		refused[row.Parent] = refused[row.Parent] || !row.Allowed
	}
	return missing, refused, nil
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

// MembershipRequestsPage reads one keyed page of the requests the caller may READ under its key, the readable total and
// the key's admission.
func (s *Store) MembershipRequestsPage(ctx context.Context, in app.RequestPageInput) (bool, int, []uuid.UUID, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.MembershipRequestsPageRow, error) {
		return bound.q.MembershipRequestsPage(ctx, sqlc.MembershipRequestsPageParams{State: in.State, Resource: in.Resource, Actor: in.Actor,
			AfterCreated: in.AfterCreated, AfterID: in.AfterID, PageSize: in.Limit})
	})
	if err != nil || len(rows) == 0 {
		return false, 0, nil, mapErr(err)
	}
	var page []uuid.UUID
	for _, row := range rows {
		if row.ID != nil {
			page = append(page, *row.ID)
		}
	}
	return rows[0].Admitted, int(rows[0].Total), page, nil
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
		rows, err := bound.q.MembershipInviteDirectory(ctx, sqlc.MembershipInviteDirectoryParams{EntryRole: res.EntryRole, Resource: res.ID,
			Role: role, ActorType: in.ActorType, Terms: in.Terms, AfterUnpromoted: in.AfterUnpromoted, AfterName: in.AfterName,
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
	rows, err := q.ViewerOpenRequests(ctx, params)
	if err != nil {
		return nil, mapErr(err)
	}
	open := &app.ViewerOpenRequests{Kinds: map[uuid.UUID]string{}, IDs: map[uuid.UUID]uuid.UUID{},
		EntryRoles: map[uuid.UUID]string{}, Roles: map[uuid.UUID][]string{}, Summaries: map[uuid.UUID]*app.MembershipRequestRecord{}}
	for _, row := range rows {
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
	return open, nil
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
	root  uuid.UUID
	scope app.SpaceSelection
	open  *app.ViewerOpenRequests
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
	selected := selectedPageMembership{root: query.Root, scope: scope, open: &app.ViewerOpenRequests{}}
	if app.ActorFrom(ctx).Anonymous {
		return selected, nil
	}
	page.ParentMembershipStatus = scope.ParentStanding()
	params := sqlc.ViewerOpenRequestsParams{
		Viewer: app.VerdictActor(ctx), ScopeID: &query.Root, WithParent: scope.ParentStanding(), Fields: scope.MembershipRequestFields,
	}
	if actorStanding {
		params.ScopeIds = slices.Concat(query.Actors, query.IDs)
		if point {
			params.ScopeIds = append(params.ScopeIds, query.Root)
		}
		if len(params.ScopeIds) == 0 {
			return selected, nil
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
	if !root.Details.IsActor && selected.scope.MembershipStatus {
		root.Details.PageMembership = selected.standing(root, selected.scope.MembershipRequestFields != nil)
	}
	if !root.FaceVisible() {
		return
	}
	if selected.scope.ParentStanding() && root.ParentID != nil {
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

// readJoinFlags reads the viewer's standing once for the faces whose selection asks for it, carries it on each, and keeps
// the selected can.join and can.apply only where the viewer may still take the action. A face the viewer already stands on
// (the entry role held, or an open application or a pending invitation of its own) offers neither, because the calls behind
// them refuse. A subspace's join also needs the self-join's ancestor check, which siblings share through their parent, and
// an organization's join the verified-domain rule.
func readJoinFlags(ctx context.Context, bound *BoundStore, headers app.BootDocument, membership selectedPageMembership, selection app.SpaceSelection) error {
	faces, requests := standingFaces(headers, selection)
	if len(faces) == 0 {
		return nil
	}
	held, err := bound.heldFaces(ctx, headers, faces, membership)
	if err != nil {
		return err
	}
	for id := range requests {
		if page := headers[id].Details.PageMembership; page != nil && requests[id] {
			page.Views = true // the face's own path asks its request or preview: its view is loaded with the page's others
		}
	}
	refused, joinable, err := bound.joinChecks(ctx, headers, faces, held)
	if err != nil {
		return err
	}
	for _, id := range faces {
		narrowJoinFlags(headers[id], held[id], slices.Contains(joinable, id), refused)
	}
	return nil
}

// standingFaces are the faces of the page whose own selection asks for the viewer's standing, by the path that reached them:
// a page face when its selection asks, the ancestors of a page face at each depth the selection asks of, the faces a chain
// path picks out of a page face's chain (its closest readable face, its containing space), the structural faces a nested
// selection asks of, the spaces a post's content lists, and an actor face that selects its membership. A face reached only through a path that asks nothing
// (a grandparent behind parent { id }) is not among them, so it is never read.
func standingFaces(headers app.BootDocument, selection app.SpaceSelection) (faces []uuid.UUID, requests map[uuid.UUID]bool) {
	asked := map[uuid.UUID]bool{}
	requests = map[uuid.UUID]bool{}
	ask := func(face *app.NodeHeader, request bool) {
		if face != nil && joinFlagFace(face) {
			asked[face.ID] = true
			requests[face.ID] = requests[face.ID] || request
		}
	}
	for _, face := range headers {
		markStanding(headers, face, selection, ask)
	}
	return slices.SortedFunc(maps.Keys(asked), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }), requests
}

// markStanding marks the faces the selection asks the standing of by the path that starts at one face of the page, and among
// them those whose selection also asks the request or the joining preview.
func markStanding(headers app.BootDocument, face *app.NodeHeader, selection app.SpaceSelection, ask func(*app.NodeHeader, bool)) {
	asked := selection.Requested
	if content, ok := face.Details.Content.(app.PostSpacesContent); ok && selection.ContentStanding != 0 {
		for _, id := range content.Spaces {
			markPath(headers, headers[id], selection.ContentStanding, asked.Content, ask)
		}
	}
	switch {
	case face.Details.IsActor:
		if slices.Contains(selection.ActorFields, "membership") {
			ask(face, asked.Page)
		}
	case face.Details.Ref == "page":
		rows, requests := selection.AncestorStanding, asked.Ancestors
		if selection.MembershipStatus {
			rows |= 1
		}
		if asked.Page {
			requests |= 1
		}
		markPath(headers, face, rows, requests, ask)
		if selection.ClosestStanding != 0 {
			markPath(headers, headers.ClosestReadable(face), selection.ClosestStanding, asked.Closest, ask)
		}
		if selection.SpaceStanding != 0 {
			markPath(headers, headers.ContainingSpace(face), selection.SpaceStanding, asked.Space, ask)
		}
	case face.Details.Ref != "" && face.Details.Ref != "parent": // a structural face; an ancestor is reached from a page face
		markPath(headers, face, selection.RefStanding, asked.Ref, ask)
	}
}

// markPath marks a face the mask asks about: bit 0 is the face, bit d its ancestor d levels above it; the requests mask names
// the faces among them that also ask the request or the joining preview.
func markPath(headers app.BootDocument, face *app.NodeHeader, mask, requests uint64, ask func(*app.NodeHeader, bool)) {
	if face == nil || mask == 0 {
		return
	}
	if mask&1 != 0 {
		ask(face, requests&1 != 0)
	}
	for depth, up := 1, face.ParentID; up != nil && depth < 64; depth++ {
		ancestor := headers[*up]
		if ancestor == nil {
			return
		}
		if mask>>depth&1 != 0 {
			ask(ancestor, requests>>depth&1 != 0)
		}
		up = ancestor.ParentID
	}
}

// joinChecks runs the ancestor check for the subspaces, and the domain rule for the organizations, that are still offered join.
func (s *BoundStore) joinChecks(ctx context.Context, headers app.BootDocument, faces []uuid.UUID, held map[uuid.UUID]bool) (refused map[uuid.UUID]bool, joinable []uuid.UUID, err error) {
	var parents, organizations []uuid.UUID
	for _, id := range faces {
		face := headers[id]
		if held[id] || !face.Details.ReadFieldVerdicts["can.join"] {
			continue
		}
		if face.Type == "organization" {
			organizations = append(organizations, id)
		} else if subspace(face) && !slices.Contains(parents, *face.ParentID) {
			parents = append(parents, *face.ParentID)
		}
	}
	if len(parents) > 0 {
		if _, refused, err = s.RefusedJoinTargets(ctx, app.VerdictActor(ctx), parents); err != nil {
			return nil, nil, err
		}
	}
	if len(organizations) > 0 && !app.ActorFrom(ctx).Anonymous { // an anonymous viewer has no address to match
		joinable, err = membershipDomainOrganizations(ctx, s.q, app.VerdictActor(ctx), organizations)
	}
	return refused, joinable, err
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

// heldFaces says which faces the viewer already stands on, by the one definition of standing (ViewerOpenRequests'
// Standing, the same as membership { status }). A face whose standing the page already read for its status takes it
// from there, the parent of a point page too. The others come from one read of the viewer's open requests and held
// roles keyed on them, and the face then carries it. An anonymous viewer stands nowhere.
func (s *BoundStore) heldFaces(ctx context.Context, headers app.BootDocument, faces []uuid.UUID, membership selectedPageMembership) (map[uuid.UUID]bool, error) {
	held := map[uuid.UUID]bool{}
	if app.ActorFrom(ctx).Anonymous {
		return held, nil
	}
	var unread []uuid.UUID
	for _, id := range faces {
		if standing, read := membership.held(id, headers[id]); read {
			held[id] = standing
		} else if standing := headers[id].Details.PageMembership; standing != nil { // read for the status of the page's parent
			held[id] = standing.Status != "NONE"
		} else {
			unread = append(unread, id)
		}
	}
	if len(unread) == 0 {
		return held, nil
	}
	open, err := readViewerOpenRequests(ctx, s.q, sqlc.ViewerOpenRequestsParams{Viewer: app.VerdictActor(ctx), ScopeIds: unread})
	if err != nil {
		return nil, fmt.Errorf("join flags: %w", err)
	}
	for _, id := range unread {
		status := open.Standing(id, open.Roles[id])
		held[id] = status != "NONE"
		// the face carries the standing the page read, for its status, request and preview
		headers[id].Details.PageMembership = &app.PageMembership{Status: status, RequestID: open.IDs[id]}
	}
	return held, nil
}

// held is the standing this page's own read of the viewer's open requests gives a face, with whether it read one: the
// root of a point page selecting membership { status }, and the actor faces a membership selection scoped.
func (selected selectedPageMembership) held(id uuid.UUID, face *app.NodeHeader) (held, read bool) {
	switch {
	case selected.open == nil:
		return false, false
	case id == selected.root && !face.Details.IsActor && selected.scope.MembershipStatus:
		return selected.open.Standing(id, face.Details.Roles) != "NONE", true // the page's own row carries the held roles
	case face.Details.IsActor && slices.Contains(selected.scope.ActorFields, "membership"):
		roles, scoped := selected.open.Roles[id]
		return scoped && selected.open.Standing(id, roles) != "NONE", scoped
	}
	return false, false
}
