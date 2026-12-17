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

var organizationRequestOwners = []string{"support"}

// recordInvitation writes send_<kind> for an organization invitation sent under Platform Support.
func recordInvitation(ctx context.Context, tx MembershipTx, res MembershipResource, request NewMembershipRequest, role audit.InitiatorRole) error {
	if role == "" || isRequestActor(ActorFrom(ctx), request.Actor) {
		return nil
	}
	return recordMembership(ctx, tx, &MembershipRequestRecord{ID: request.ID, Resource: res.ID, Kind: request.Kind,
		Actor: request.Actor, Roles: request.Roles}, "send", role, nil, nil)
}

// recordAnswer audits an organization request answered under Platform Support. An acceptance otherwise
// credits the audited offer's initiator and role when its initiator still exists.
func recordAnswer(ctx context.Context, tx MembershipTx, plan *respondPlan) error {
	request := plan.request
	if request.ResourceType != "organization" || (request.Actor == nil && (request.Kind != "platform_invitation" || plan.step.Event != "CANCEL")) {
		return nil
	}
	answer := map[string]any{"event": plan.step.Event, "state": plan.settledState()}
	verb := strings.ToLower(plan.step.Event)
	role, err := tx.Audit().AuthorisingRole(ctx, request.Actor, organizationRequestOwners...)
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

// recordMembership appends one organization_administration entry for the request, correlated by its id:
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
