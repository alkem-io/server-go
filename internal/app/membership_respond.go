package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

type MembershipRequestRecord struct {
	ID, Resource              uuid.UUID
	ResourceType, Kind, State string
	Actor                     *uuid.UUID
	Email                     *string
	Roles                     []string
	InvitedToParent           *bool
	CreatedBy                 uuid.UUID
	WithheldRoles             []kind.WithheldRole
	Message, Language         *string
	Answers                   json.RawMessage
	ProfileCreated            *bool
	Expired                   bool
	CreatedAt, UpdatedAt      time.Time
	DecidedBy                 *uuid.UUID
	DecidedAt                 *time.Time
}

type RequestTransition struct {
	From, Event, To, Privilege string
}

// RespondResult names what the response settled; the resolver projects MembershipResult from it.
type RespondResult struct {
	Request, Resource uuid.UUID
}

// pendingRequestStates are the open states of the request machines (an e-mail invitation's is pending);
// a request leaving them retires what it granted.
var pendingRequestStates = []string{"invited", "accepting", "new", "approving", "pending"}

// Respond runs one declared lifecycle event on a request (the request runner): the transition's
// one privilege on the request, the state and its fact, the kind's effect at most once in its intermediate state and
// that state's declared completion, all in one transaction.
func (s *MembershipService) Respond(ctx context.Context, id uuid.UUID, event string) (*RespondResult, error) {
	return s.respond(ctx, id, strings.ToUpper(strings.TrimSpace(event)), "")
}

func (s *MembershipService) RevokeOffer(ctx context.Context, id uuid.UUID) (*RespondResult, error) {
	return s.respond(ctx, id, "CANCEL", "membership_offer")
}

func (s *MembershipService) respond(ctx context.Context, id uuid.UUID, event, expectedKind string) (*RespondResult, error) {
	if err := writer(ctx); err != nil {
		return nil, err
	}
	result := RespondResult{Request: id}
	err := s.Repo.WithMembership(ctx, func(ctx context.Context, tx MembershipTx) error {
		plan, err := planResponse(ctx, tx, id, event, expectedKind)
		if err != nil {
			return err
		}
		result.Resource = plan.request.Resource
		if err := s.respondIntent(ctx, tx, plan); err != nil {
			return err
		}
		return recordAnswer(ctx, tx, plan)
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// respondPlan is the response decided before the write: the request, its kind's machine and effect, and the one
// transition whose privilege the requester holds on the request.
type respondPlan struct {
	request     *MembershipRequestRecord
	transitions []RequestTransition
	step        RequestTransition
	handler     kind.MembershipHandler
}

// settledState is the state the response leaves the request in: an intermediate state's declared completion, otherwise the step's own.
func (p *respondPlan) settledState() string {
	if p.handler != nil && p.step.To == p.handler.State() {
		if done, ok := requestTransition(p.transitions, p.step.To, p.handler.Completion()); ok {
			return done.To
		}
	}
	return p.step.To
}

func planResponse(ctx context.Context, tx MembershipTx, id uuid.UUID, event, expectedKind string) (*respondPlan, error) {
	request, err := tx.Request(ctx, id)
	if err != nil {
		return nil, err
	}
	if expectedKind != "" && request.Kind != expectedKind {
		return nil, domain.ErrNotFound
	}
	plan := &respondPlan{request: request}
	machines, err := tx.RequestTransitions(ctx, []string{request.Kind})
	if err != nil {
		return nil, err
	}
	plan.transitions = machines[plan.request.Kind]
	plan.handler, _ = kind.Membership(plan.request.Kind)
	var offered RequestTransition
	for _, step := range clientSteps(plan.request, plan.transitions) {
		if step.Event == event {
			offered = step
		}
	}
	read := AuthorizationDemand{id, AuthorizationPrivilege(credential.PrivilegeRead().String())}
	act := AuthorizationDemand{id, cmp.Or(AuthorizationPrivilege(offered.Privilege), read.Privilege)} // an unavailable event is refused only to a reader
	decisions, err := tx.EvaluateAuthorization(ctx, []AuthorizationDemand{read, act}, false)
	if err != nil {
		return nil, err
	}
	allowed := map[AuthorizationDemand]bool{}
	for _, d := range decisions {
		allowed[AuthorizationDemand{d.Target, d.Privilege}] = d.Allowed
	}
	// The event's privilege admits without READ, as legacy gated each request event on its privilege alone; a reader
	// without the privilege is forbidden, anyone else finds nothing.
	switch {
	case !allowed[act] && allowed[read]:
		return nil, domain.ErrForbidden
	case !allowed[act]:
		return nil, domain.ErrNotFound
	}
	if offered.Event == "" {
		return nil, fmt.Errorf("event %q from %q: %w", event, plan.request.State, domain.ErrInvalid)
	}
	if forbidsOrganizationSelfDecision(ActorFrom(ctx), request, offered.Event) {
		return nil, domain.ErrForbidden
	}
	plan.step = offered
	return plan, nil
}

// An organization decision cannot approve the deciding actor's own application or cancel its own invitation, as the
// legacy community gate refused. Rejecting, archiving or reopening its own application stays: it withdraws the
// application or returns it for someone else's approval. Invitees can still answer their invitations.
func forbidsOrganizationSelfDecision(actor ActorContext, request *MembershipRequestRecord, event string) bool {
	if request.ResourceType != "organization" || !isRequestActor(actor, request.Actor) {
		return false
	}
	return request.Kind == "membership_application" && event == "APPROVE" ||
		request.Kind == "membership_invitation" && event == "CANCEL"
}

func isRequestActor(actor ActorContext, target *uuid.UUID) bool {
	return target != nil && *target == actor.Effective
}

// respondIntent is the response transaction: the transition from the state the plan read, the effect and its
// completion, and an application's reopen fact.
func (s *MembershipService) respondIntent(ctx context.Context, tx MembershipTx, plan *respondPlan) error {
	request := plan.request
	res, err := tx.MembershipResource(ctx, request.Resource)
	if err != nil {
		return err
	}
	if err := settle(ctx, tx, request, request.State, plan.step.To, nil); err != nil {
		return err
	}
	if plan.handler != nil && plan.step.To == plan.handler.State() {
		return runEffect(ctx, tx, request, res, plan.handler, plan.transitions)
	}
	if request.Kind != "membership_application" || plan.step.Event != "REOPEN" {
		return nil
	}
	fact, err := membershipFact(ctx, tx, "membership.requested.v1", res.ID, request.Roles,
		map[string]uuid.UUID{"effective": VerdictActor(ctx), "requester": *request.Actor},
		map[string]any{"request_id": request.ID, "direction": "inbound", "language": request.Language})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, fact)
}

func requestTransition(transitions []RequestTransition, from, event string) (RequestTransition, bool) {
	for _, t := range transitions {
		if t.From == from && t.Event == event {
			return t, true
		}
	}
	return RequestTransition{}, false
}

// settle persists one transition; a request leaving its open states retires the credentials granted through it.
func settle(ctx context.Context, tx MembershipTx, request *MembershipRequestRecord, from, state string, withheld []kind.WithheldRole) error {
	decider := VerdictActor(ctx)
	var stored []byte
	if withheld != nil {
		data, err := json.Marshal(withheld)
		if err != nil {
			return err
		}
		stored = data
	}
	if err := tx.SetRequestState(ctx, request.ID, from, state, &decider, stored); err != nil {
		return err
	}
	if slices.Contains(pendingRequestStates, state) {
		return nil
	}
	if err := tx.RetireRequestGrants(ctx, request.ID); err != nil {
		return err
	}
	if request.Actor == nil || (request.Kind != "membership_application" && request.Kind != "membership_invitation") {
		return nil
	}
	switch state {
	case "accepted", "approved", "rejected":
		extra := map[string]any{"request_id": request.ID, "request_kind": request.Kind, "state": state}
		if len(withheld) > 0 {
			extra["withheld_roles"] = withheld
		}
		facts, err := membershipFact(ctx, tx, "membership.decided.v1", request.Resource, request.Roles,
			map[string]uuid.UUID{"effective": decider, "member": *request.Actor}, extra)
		if err != nil {
			return err
		}
		return tx.Enqueue(ctx, facts)
	}
	return nil
}

// runEffect invokes the kind's effect once in its intermediate state, then that state's declared completion.
func runEffect(ctx context.Context, tx MembershipTx, request *MembershipRequestRecord, res MembershipResource, handler kind.MembershipHandler, transitions []RequestTransition) error {
	if request.Actor == nil {
		return fmt.Errorf("request %s has no addressed actor: %w", request.ID, domain.ErrInvalid)
	}
	completion, ok := requestTransition(transitions, handler.State(), handler.Completion())
	if !ok {
		return fmt.Errorf("%s declares no %s from %s: %w", request.Kind, handler.Completion(), handler.State(), domain.ErrInvalid)
	}
	offerer, err := liveOfferer(ctx, tx, request.CreatedBy)
	if err != nil {
		return err
	}
	fx := &membershipEffects{tx: tx, entryRole: res.EntryRole, joined: map[uuid.UUID][]string{}, openOnly: request.Kind == "membership_application"}
	req := kind.MembershipRequest{ID: request.ID, Resource: request.Resource, Actor: *request.Actor, ResourceType: res.Type, EntryRole: res.EntryRole,
		Roles: request.Roles, InvitedToParent: request.InvitedToParent != nil && *request.InvitedToParent, Offerer: offerer}
	if fx.openOnly && res.ParentType == "space" {
		if err := fx.JoinAncestors(ctx, req); err != nil {
			return err
		}
	}
	withheld, err := handler.Effect(ctx, fx, req)
	if err != nil {
		return err
	}
	if err := settle(ctx, tx, request, handler.State(), completion.To, withheld); err != nil {
		return err
	}
	return fx.joinedFacts(ctx, request)
}

// membershipEffects implements the kind effect port over the one grant path; it records each resource the actor
// newly joined so the response writes one member.joined.v1 per gain.
type membershipEffects struct {
	tx        MembershipTx
	entryRole string
	joined    map[uuid.UUID][]string
	order     []uuid.UUID
	openOnly  bool
}

// liveOfferer is the inviting actor while it still exists as itself; a parked or erased one has gone (offerer_deleted).
func liveOfferer(ctx context.Context, tx MembershipTx, createdBy uuid.UUID) (*uuid.UUID, error) {
	facts, err := tx.MembershipRoles().ActorFacts(ctx, []uuid.UUID{createdBy})
	if err != nil {
		return nil, err
	}
	if fact, ok := facts[createdBy]; !ok || fact.ActorType == "parked_actor" {
		return nil, nil
	}
	return &createdBy, nil
}

func (fx *membershipEffects) JoinAncestors(ctx context.Context, req kind.MembershipRequest) error {
	ancestors, err := fx.tx.MissingAncestors(ctx, req.Resource, req.Actor, req.EntryRole, fx.openOnly)
	if err != nil {
		return err
	}
	for _, id := range ancestors {
		if err := fx.grant(ctx, req, id, req.EntryRole, ""); err != nil {
			return err
		}
	}
	return nil
}

func (fx *membershipEffects) Grant(ctx context.Context, req kind.MembershipRequest, role string) error {
	held, err := fx.tx.HeldRoles(ctx, req.Actor, req.Resource)
	if err != nil || slices.Contains(held, role) {
		return err
	}
	return fx.grant(ctx, req, req.Resource, role, "")
}

func (fx *membershipEffects) OffererCanInvite(ctx context.Context, resource, offerer uuid.UUID) (bool, error) {
	return fx.tx.MembershipRoles().OffererCanInvite(ctx, resource, offerer)
}

func (fx *membershipEffects) grant(ctx context.Context, req kind.MembershipRequest, resource uuid.UUID, role, mode string) error {
	if err := AdmitMembershipGrants(ctx, fx.tx, req.Actor, req.ID, role, MembershipPlacement{resource, mode}); err != nil {
		return err
	}
	decider := VerdictActor(ctx)
	err := fx.tx.Credentials().Grant(ctx, &credential.Credential{ActorID: req.Actor, ResourceID: resource, Role: credential.Role(role), IssuedBy: &decider})
	if errors.Is(err, domain.ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, seen := fx.joined[resource]; !seen {
		fx.order = append(fx.order, resource)
	}
	fx.joined[resource] = append(fx.joined[resource], role)
	return nil
}

// joinedFacts writes member.joined.v1 for each entry-role gain. Only the invited space replaces its
// general join notice with an invitation response. Any ancestors joined as a prerequisite announce a direct join.
func (fx *membershipEffects) joinedFacts(ctx context.Context, request *MembershipRequestRecord) error {
	for _, resource := range fx.order {
		origin := "direct"
		if request.Kind == "membership_invitation" && resource == request.Resource {
			origin = "invitation"
		}
		roles := fx.joined[resource]
		if !slices.Contains(roles, fx.entryRole) {
			continue
		}
		extra := map[string]any{"origin": origin, "request_id": request.ID}
		fact, err := membershipFact(ctx, fx.tx, "member.joined.v1", resource, roles,
			map[string]uuid.UUID{"effective": VerdictActor(ctx), "member": *request.Actor}, extra)
		if err != nil {
			return err
		}
		if err := fx.tx.Enqueue(ctx, fact); err != nil {
			return err
		}
	}
	return nil
}
