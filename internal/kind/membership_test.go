package kind

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type grantLog struct {
	roles     []string
	canInvite bool
}

func (g *grantLog) JoinAncestors(context.Context, MembershipRequest) error { return nil }
func (g *grantLog) OffererCanInvite(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return g.canInvite, nil
}

func (g *grantLog) Grant(_ context.Context, _ MembershipRequest, role string) error {
	g.roles = append(g.roles, role)
	return nil
}

// The offer's standing decides the extra roles in legacy's order (role.set.service.ts:2570-2613); the entry role is
// granted whatever it is.
func TestInvitationAcceptWithholdsExtraRolesByOfferStanding(t *testing.T) {
	invitee, offerer := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name, resourceType, reason string
		offerer                    *uuid.UUID
		canInvite                  bool
	}{
		{"offerer gone", "space", "offerer_deleted", nil, false},
		{"offerer gone from an organization", "organization", "offerer_deleted", nil, true},
		{"organization offerer lost its standing", "organization", "standing_lost", &offerer, false},
		{"organization offerer still invites", "organization", "", &offerer, true},
		{"organization self offer", "organization", "self_offer", &invitee, true},
		{"self offer", "space", "self_offer", &invitee, false},
		{"standing offer", "space", "", &offerer, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &grantLog{canInvite: tc.canInvite}
			withheld, err := invitationAccept{}.Effect(t.Context(), fx, MembershipRequest{Actor: invitee, ResourceType: tc.resourceType,
				EntryRole: "member", Roles: []string{"member", "lead"}, Offerer: tc.offerer})
			require.NoError(t, err)
			if tc.reason == "" {
				require.Empty(t, withheld)
				require.Equal(t, []string{"member", "lead"}, fx.roles)
				return
			}
			require.Equal(t, []WithheldRole{{Role: "lead", Reason: tc.reason}}, withheld)
			require.Equal(t, []string{"member"}, fx.roles)
		})
	}
}
