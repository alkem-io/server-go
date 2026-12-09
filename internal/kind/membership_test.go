package kind

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type grantLog struct{ roles []string }

func (g *grantLog) JoinAncestors(context.Context, MembershipRequest) error { return nil }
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
	}{
		{"offerer gone", "space", "offerer_deleted", nil},
		{"organization standing has no verdict yet", "organization", "standing_lost", &offerer},
		{"self offer", "space", "self_offer", &invitee},
		{"standing offer", "space", "", &offerer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &grantLog{}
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
