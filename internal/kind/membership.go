package kind

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ErrRoleCapacity is the effect port's refusal of a role whose declared maximum is reached.
var ErrRoleCapacity = errors.New("role capacity reached")

// MembershipRequest is the request a kind's response effect acts on (the request runner).
type MembershipRequest struct {
	ID, Resource, Actor uuid.UUID
	ResourceType        string
	EntryRole           string
	Roles               []string
	InvitedToParent     bool
	Offerer             *uuid.UUID // nil once the inviting actor is gone
}

type WithheldRole struct {
	Role   string `json:"role"`
	Reason string `json:"reason"`
}

// MembershipEffects is the bounded port an effect writes through; it never exposes the transaction.
type MembershipEffects interface {
	// JoinAncestors grants the entry role on every ancestor space the actor lacks it on, top-down.
	JoinAncestors(ctx context.Context, req MembershipRequest) error
	// Grant gives the actor one role on the request's resource; ErrRoleCapacity when its maximum is reached.
	Grant(ctx context.Context, req MembershipRequest, role string) error
	// OffererCanInvite is whether the offering actor still holds INVITE on the resource.
	OffererCanInvite(ctx context.Context, resource, offerer uuid.UUID) (bool, error)
}

// MembershipHandler is a request kind's effect: State is the intermediate state it runs in, Completion
// the declared event that settles it.
type MembershipHandler interface {
	State() string
	Completion() string
	Effect(ctx context.Context, fx MembershipEffects, req MembershipRequest) ([]WithheldRole, error)
}

var membershipHandlers = map[string]MembershipHandler{
	"membership_invitation":  invitationAccept{},
	"membership_application": applicationApprove{},
}

// Membership returns the response effect of a request kind; kinds without one have structural transitions only.
func Membership(kind string) (MembershipHandler, bool) {
	h, ok := membershipHandlers[kind]
	return h, ok
}

// invitationAccept follows legacy acceptInvitationToRoleSet (role.set.service.ts:894-954, 2299-2516): the entry role,
// the ancestors when invited to the parent, then each offered extra role, a refused one withheld with its reason.
// The offer's standing is checked first, in legacy's order (S:2570-2613): an offerer gone withholds every extra role; on an
// organization the extra roles are granted only while the offerer still holds INVITE on it, as its admins and owners and Support do
// (S:2582-2643), and withheld as standing_lost otherwise; an offerer offering itself withholds them as self_offer.
type invitationAccept struct{}

func (invitationAccept) State() string      { return "accepting" }
func (invitationAccept) Completion() string { return "ACCEPTED" }

func (invitationAccept) Effect(ctx context.Context, fx MembershipEffects, req MembershipRequest) ([]WithheldRole, error) {
	if req.InvitedToParent {
		if err := fx.JoinAncestors(ctx, req); err != nil {
			return nil, err
		}
	}
	if err := fx.Grant(ctx, req, req.EntryRole); err != nil {
		return nil, fmt.Errorf("entry role %s: %w", req.EntryRole, err)
	}
	withheld := []WithheldRole{}
	standing, err := offerStanding(ctx, fx, req)
	if err != nil {
		return nil, err
	}
	for _, role := range req.Roles {
		switch {
		case role == req.EntryRole:
		case standing != "":
			withheld = append(withheld, WithheldRole{Role: role, Reason: standing})
		default:
			err := fx.Grant(ctx, req, role)
			if errors.Is(err, ErrRoleCapacity) {
				withheld = append(withheld, WithheldRole{Role: role, Reason: "role_limits"})
			} else if err != nil {
				return nil, fmt.Errorf("extra role %s: %w", role, err)
			}
		}
	}
	return withheld, nil
}

// offerStanding is the reason every extra role of the offer is withheld, or empty when the offer stands.
func offerStanding(ctx context.Context, fx MembershipEffects, req MembershipRequest) (string, error) {
	if req.Offerer == nil {
		return "offerer_deleted", nil
	}
	if req.ResourceType == "organization" {
		can, err := fx.OffererCanInvite(ctx, req.Resource, *req.Offerer)
		if err != nil {
			return "", err
		}
		if !can {
			return "standing_lost", nil
		}
	}
	if *req.Offerer == req.Actor {
		return "self_offer", nil
	}
	return "", nil
}

// applicationApprove grants the applied entry role; missing ancestors are joined by the app's declared
// combined-application decision (InvitedToParent carries it), as legacy ensureMemberOfRoleSetAndAncestors.
type applicationApprove struct{}

func (applicationApprove) State() string      { return "approving" }
func (applicationApprove) Completion() string { return "APPROVED" }

func (applicationApprove) Effect(ctx context.Context, fx MembershipEffects, req MembershipRequest) ([]WithheldRole, error) {
	if req.InvitedToParent {
		if err := fx.JoinAncestors(ctx, req); err != nil {
			return nil, err
		}
	}
	return []WithheldRole{}, fx.Grant(ctx, req, req.EntryRole)
}
