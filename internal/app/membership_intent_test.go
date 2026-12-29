package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

var errMembershipStorage = errors.New("membership storage failed")

// This port supplies failures that are impractical to time against the live
// transaction. The HTTP suite owns verdict, disposition and committed writes.
type failingMembershipTx struct {
	MembershipTx
	step string
}

func (f failingMembershipTx) failure(step string) error {
	if f.step == step {
		return errMembershipStorage
	}
	return nil
}

func (f failingMembershipTx) WithMembership(ctx context.Context, run func(context.Context, MembershipTx) error) error {
	return run(ctx, f)
}

func (f failingMembershipTx) EvaluateAuthorization(_ context.Context, demands []AuthorizationDemand, _ bool) ([]AuthorizationDecision, error) {
	return []AuthorizationDecision{{Target: demands[0].Target, Privilege: demands[0].Privilege, Allowed: f.step != "denied"}}, nil
}

func (f failingMembershipTx) MembershipResource(_ context.Context, resource uuid.UUID) (MembershipResource, error) {
	res := MembershipResource{ID: resource, Type: "space", ParentType: "space", EntryRole: "member"}
	if f.step == "wrong resource type" {
		res.Type = "organization"
	}
	return res, f.failure("resource")
}

func (f failingMembershipTx) DomainOrganizations(_ context.Context, actor uuid.UUID, _ *uuid.UUID) ([]uuid.UUID, error) {
	return []uuid.UUID{actor}, f.failure("domains")
}

func (f failingMembershipTx) InviteTargets(context.Context, MembershipResource, []uuid.UUID, []string) ([]InviteTarget, error) {
	return []InviteTarget{{}}, f.failure("targets")
}

func (f failingMembershipTx) MissingAncestors(context.Context, uuid.UUID, uuid.UUID, string, bool) ([]uuid.UUID, error) {
	return nil, f.failure("ancestors")
}

func (f failingMembershipTx) RefusedJoinTargets(_ context.Context, _ uuid.UUID, parents []uuid.UUID) (map[uuid.UUID][]uuid.UUID, map[uuid.UUID]bool, error) {
	return map[uuid.UUID][]uuid.UUID{parents[0]: {uuid.New()}}, nil, f.failure("ancestors") // one missing ancestor
}

func (f failingMembershipTx) RoleCapacity(_ context.Context, _, _ uuid.UUID, _ string, placements []MembershipPlacement) (map[uuid.UUID]MembershipRoleUsage, error) {
	return map[uuid.UUID]MembershipRoleUsage{placements[0].Resource: {}}, f.failure("capacity")
}

func (f failingMembershipTx) ApplicationForm(context.Context, uuid.UUID, uuid.UUID) (ApplicationForm, error) {
	return ApplicationForm{}, nil
}

func (f failingMembershipTx) ClaimVerifiedEmailInvitations(context.Context, uuid.UUID) ([]ClaimedEmailInvitation, error) {
	return nil, nil
}

func TestJoinPropagatesAdmissionFailures(t *testing.T) {
	actor, resource := uuid.New(), uuid.New()
	ctx := WithActor(t.Context(), ActorContext{Requester: actor, Effective: actor})
	for _, step := range []string{"domains", "resource", "targets", "ancestors", "capacity", "wrong resource type"} {
		t.Run(step, func(t *testing.T) {
			s := MembershipService{Repo: failingMembershipTx{step: step}}
			want := errMembershipStorage
			if step == "wrong resource type" {
				want = domain.ErrNotFound
			}
			require.ErrorIs(t, s.Join(ctx, actor, resource, step == "domains"), want)
		})
	}
}

func TestApplyPropagatesAdmissionFailures(t *testing.T) {
	actor, resource := uuid.New(), uuid.New()
	ctx := WithActor(t.Context(), ActorContext{Requester: actor, Effective: actor})
	for _, step := range []string{"denied", "capacity", "ancestors"} {
		t.Run(step, func(t *testing.T) {
			s := MembershipService{Repo: failingMembershipTx{step: step}}
			want := errMembershipStorage
			if step == "denied" {
				want = domain.ErrNotFound
			}
			result, err := s.Apply(ctx, actor, resource, json.RawMessage("[]"))
			require.ErrorIs(t, err, want)
			require.Nil(t, result)
		})
	}
}

func TestRegistrationPropagatesMembershipFailures(t *testing.T) {
	for _, kind := range []string{invitationClaimRegisteredFact, invitationClaimVerifiedFact} {
		event := OutboxMessage{Kind: kind, AggregateID: uuid.New(), Payload: json.RawMessage(`{"became_verified":true}`)}
		for _, step := range []string{"domains", "resource"} {
			t.Run(kind+"/"+step, func(t *testing.T) {
				c := InvitationClaimConsumer{Repo: failingMembershipTx{step: step}, Actor: uuid.New()}
				require.ErrorIs(t, c.Handle(t.Context(), event), errMembershipStorage)
			})
		}
	}
}
