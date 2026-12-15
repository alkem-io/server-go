package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type directWriteVerdicts struct {
	MembershipRoleRepository
	t              *testing.T
	resource       uuid.UUID
	grant          AuthorizationPrivilege
	read, assigned bool
}

func (v directWriteVerdicts) EvaluateAuthorization(_ context.Context, demands []AuthorizationDemand, proofs bool) ([]AuthorizationDecision, error) {
	require.False(v.t, proofs)
	require.ElementsMatch(v.t, []AuthorizationDemand{{Target: v.resource, Privilege: "READ"}, {Target: v.resource, Privilege: v.grant}}, demands)
	return []AuthorizationDecision{
		{Target: v.resource, Privilege: v.grant, Allowed: v.assigned},
		{Target: v.resource, Privilege: "READ", Allowed: v.read},
	}, nil
}

func TestDirectAssignmentRequiresResourceReadSeparatelyFromGrant(t *testing.T) {
	for _, actorType := range []string{"virtual_contributor", "user", "organization"} {
		for _, cell := range []struct {
			name           string
			read, assigned bool
			want           error
		}{
			{"neither", false, false, domain.ErrNotFound},
			{"grant without read", false, true, domain.ErrNotFound},
			{"read without grant", true, false, domain.ErrForbidden},
			{"read and grant", true, true, nil},
		} {
			t.Run(actorType+"/"+cell.name, func(t *testing.T) {
				grant := AuthorizationPrivilege("ASSIGN")
				if actorType == "virtual_contributor" {
					grant = "ASSIGN_VC_FROM_ACCOUNT"
				}
				resource := uuid.New()
				change := roleChange{
					resource: resource, target: uuid.New(), action: "setRoles",
					subject: RoleChangeSubject{ResourceType: "space", TargetType: actorType},
					repo:    directWriteVerdicts{t: t, resource: resource, grant: grant, read: cell.read, assigned: cell.assigned},
					plan:    roleChangePlan{adds: []RoleDeclaration{{Role: "member", GrantPrivilege: string(grant)}}},
				}
				err := change.authorize(t.Context())
				if cell.want != nil {
					require.ErrorIs(t, err, cell.want)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}
