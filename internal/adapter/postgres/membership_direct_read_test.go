package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type directPickerVerdicts struct {
	t              *testing.T
	actor          app.ActorContext
	resource       uuid.UUID
	grant          app.AuthorizationPrivilege
	read, assigned bool
	calls          int
}

func (v *directPickerVerdicts) EvaluateAuthorization(ctx context.Context, demands []app.AuthorizationDemand, proofs bool) ([]app.AuthorizationDecision, error) {
	v.calls++
	require.Equal(v.t, v.actor, app.ActorFrom(ctx))
	require.False(v.t, proofs)
	if v.resource == entity.PlatformID {
		require.Equal(v.t, []app.AuthorizationDemand{{Target: v.resource, Privilege: v.grant}}, demands)
		return []app.AuthorizationDecision{{Target: v.resource, Privilege: v.grant, Allowed: v.assigned}}, nil
	}
	require.ElementsMatch(v.t, []app.AuthorizationDemand{{Target: v.resource, Privilege: "READ"}, {Target: v.resource, Privilege: v.grant}}, demands)
	// The evaluator's answer order is not part of the admission contract.
	return []app.AuthorizationDecision{
		{Target: v.resource, Privilege: v.grant, Allowed: v.assigned},
		{Target: v.resource, Privilege: "READ", Allowed: v.read},
	}, nil
}

func (v *directPickerVerdicts) DirectCandidates(ctx context.Context, resource uuid.UUID, role string, _ *string, _ *string) ([]app.DirectCandidate, map[app.AuthorizationPrivilege]bool, error) {
	require.Equal(v.t, v.resource, resource)
	require.Equal(v.t, "member", role)
	allowed, err := directCandidatePrivileges(ctx, v, resource, []string{string(v.grant)})
	if err == nil {
		require.Equal(v.t, map[app.AuthorizationPrivilege]bool{v.grant: v.assigned}, allowed, "READ must never be returned as a grant")
	}
	return nil, allowed, err
}

func TestDirectPickerRequiresResourceReadSeparatelyFromGrant(t *testing.T) {
	for _, target := range []struct {
		actorType string
		grant     app.AuthorizationPrivilege
	}{
		{"virtual_contributor", "ASSIGN_VC_FROM_ACCOUNT"},
		{"user", "ASSIGN"},
		{"organization", "ASSIGN"},
	} {
		for _, cell := range []struct {
			name           string
			read, assigned bool
		}{
			{"neither", false, false},
			{"grant without read", false, true},
			{"read without grant", true, false},
			{"read and grant", true, true},
		} {
			t.Run(target.actorType+"/"+cell.name, func(t *testing.T) {
				actor := app.ActorContext{Requester: uuid.New(), Effective: uuid.New()}
				verdicts := &directPickerVerdicts{t: t, actor: actor, resource: uuid.New(), grant: target.grant, read: cell.read, assigned: cell.assigned}
				service := app.MembershipRoleService{Candidates: verdicts}
				page, err := service.DirectCandidates(app.WithActor(t.Context(), actor), app.MembershipListInput{Resource: verdicts.resource, Role: new("member"), ActorType: &target.actorType}, 10, nil, app.SpaceSelection{})
				require.Equal(t, 1, verdicts.calls)
				if !cell.read {
					require.ErrorIs(t, err, domain.ErrNotFound)
					require.Nil(t, page)
					return
				}
				if !cell.assigned {
					require.ErrorIs(t, err, domain.ErrForbidden)
					require.Nil(t, page)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, page)
				require.Empty(t, page.Members)
			})
		}
	}
}

func TestPlatformDirectRolePreservesOrdinaryAdmission(t *testing.T) {
	for _, cell := range []struct {
		name    string
		allowed bool
	}{
		{"allowed", true},
		{"refused", false},
	} {
		t.Run(cell.name, func(t *testing.T) {
			actor := app.ActorContext{Requester: uuid.New(), Effective: uuid.New()}
			verdicts := &directPickerVerdicts{
				t: t, actor: actor, resource: entity.PlatformID,
				grant: "PLATFORM_ROLES_ASSIGN", assigned: cell.allowed,
			}
			allowed, err := directCandidatePrivileges(app.WithActor(t.Context(), actor), verdicts, entity.PlatformID, []string{string(verdicts.grant)})
			require.NoError(t, err)
			require.Equal(t, 1, verdicts.calls)
			require.Equal(t, map[app.AuthorizationPrivilege]bool{verdicts.grant: cell.allowed}, allowed)
		})
	}
}
