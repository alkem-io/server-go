package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

// recordInvitation writes send_<kind> for an organisation invitation to an actor sent under Platform Support
// (FR-006); an e-mail invitation writes nothing (OD-3).
func recordInvitation(ctx context.Context, tx MembershipTx, res MembershipResource, request NewMembershipRequest) error {
	if res.Type != "organization" || request.Actor == nil {
		return nil
	}
	role, err := tx.Audit().AuthorisingRole(ctx, request.Actor, "support")
	if err != nil || role == "" {
		return err
	}
	return recordMembership(ctx, tx, &MembershipRequestRecord{ID: request.ID, Resource: res.ID, Kind: request.Kind,
		Actor: request.Actor, Roles: request.Roles}, "send", role, nil, nil)
}

// recordAnswer writes <event>_<kind> for an answer to an organisation request addressed to an actor given under
// Platform Support (FR-006); an acceptance otherwise is credited to the audited offer's initiator and role, when there
// is one and its initiator still exists (FR-007, spec D-2).
func recordAnswer(ctx context.Context, tx MembershipTx, plan *respondPlan) error {
	request := plan.request
	if request.ResourceType != "organization" || request.Actor == nil {
		return nil
	}
	answer := map[string]any{"event": plan.step.Event, "state": plan.step.To}
	verb := strings.ToLower(plan.step.Event)
	role, err := tx.Audit().AuthorisingRole(ctx, request.Actor, "support")
	if err != nil {
		return err
	}
	if role != "" {
		return recordMembership(ctx, tx, request, verb, role, nil, answer)
	}
	if plan.step.Event != "ACCEPT" {
		return nil
	}
	offer, err := tx.Audit().FindCorrelated(ctx, *request.Actor, roleChangeTypes["organization"], request.ID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil || offer.InitiatorID == nil {
		return err
	}
	return recordMembership(ctx, tx, request, verb, offer.InitiatorRole, offer.InitiatorID, answer)
}

// recordMembership appends one organization_administration entry for the request (spec D-3), correlated by its id:
// ids and role names only, never an e-mail address, a message or an answer.
func recordMembership(ctx context.Context, tx MembershipTx, request *MembershipRequestRecord, verb string, role audit.InitiatorRole, initiator *uuid.UUID, extra map[string]any) error {
	detail := map[string]any{"resource": request.Resource, "request": request.ID, "kind": request.Kind, "roles": request.Roles}
	maps.Copy(detail, extra)
	payload, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return tx.Audit().Append(ctx, &audit.Write{Category: roleChangeTypes["organization"], Action: verb + "_" + request.Kind,
		SubjectID: request.Actor, InitiatorRole: role, Initiator: initiator, Outcome: audit.OutcomeCommitted,
		CorrelationID: &request.ID, Payload: payload})
}
