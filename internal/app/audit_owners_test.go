package app_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAuditOwnersHoldTheSeededPrivilege(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	owner := &user.User{Email: "fixture-owner@audit-owners.test"}
	_, err := testkit.SeedUserGraph(ctx, pool, owner, "Fixture owner")
	require.NoError(t, err)
	var org, space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('audit-owners','Audit organization',p_created_by=>$1)->>'organization_id')::uuid`, owner.ID).Scan(&org))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'audit-owners','Audit space',
 '{"visibility":"active","parent_rights_policy":"closed","allow_platform_support_as_admin":true}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner.ID).Scan(&space))

	for _, tc := range []struct {
		name, privilege string
		target          uuid.UUID
		owners          []string
	}{
		{"platform_role_changes", "FEATURE_ROLE_ASSIGN", entity.PlatformID, app.AuditRoleChangeOwners["platform"]},
		{"organization_role_changes", "PLATFORM_SUPPORT_ORG_MEMBERSHIP", org, app.AuditRoleChangeOwners["organization"]},
		{"organization_invites", "INVITE", org, app.AuditOrganizationRequestOwners},
		{"second_factor_reset", "PLATFORM_SECOND_FACTOR_RESET", entity.PlatformID, app.AuditSecondFactorResetOwners},
		{"form_response_moderation", "CREATE", space, app.AuditFormResponseDeleteOwners},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotEmpty(t, tc.owners)
			for _, role := range tc.owners {
				actor := &user.User{Email: tc.name + "-" + role + "@audit-owners.test"}
				_, err := testkit.SeedUserGraph(ctx, pool, actor, role)
				require.NoError(t, err)
				_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),$2)`, actor.ID, role)
				require.NoError(t, err)
				bound := app.WithActor(ctx, app.ActorContext{Requester: actor.ID, Effective: actor.ID})
				allowed, err := store.Credentials().HasPrivilege(bound, actor.ID, tc.target, tc.privilege)
				require.NoError(t, err)
				require.True(t, allowed, "%s requires %s", role, tc.privilege)
			}
		})
	}
}
