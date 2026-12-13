package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestOfferExchangeReadsTheEntryRoleAndTheIssuerStanding runs the statements an exchange of a link to an organization's Admin
// reads the entry role, the roles held and the issuer's standing with, so that the plan guard of this package audits them.
func TestOfferExchangeReadsTheEntryRoleAndTheIssuerStanding(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := t.Context()
	var issuer, org uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'offer-issuer@fixture.invalid','Offer','Issuer','Offer issuer')->>'user_id')::uuid`).Scan(&issuer))
	_, err := pool.Exec(ctx, `UPDATE credential_allowed_role SET entry_modes=ARRAY['invite']::authz_entry_mode[] WHERE resource_type='organization' AND role::text='admin' AND resource_id IS NULL`)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('offer-plan-org','Offer plan org',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, issuer).Scan(&org))
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'admin')`, issuer, org)
	require.NoError(t, err)

	require.NoError(t, store.WithOfferExchange(ctx, func(ctx context.Context, tx app.OfferTransaction) error {
		admission, err := tx.OfferAdmission(ctx, org, credential.RoleAdmin)
		require.NoError(t, err)
		require.Equal(t, credential.Role("associate"), admission.EntryRole, "the entry role of the target comes with the offered role")
		roles, err := tx.HeldRoles(ctx, issuer, org)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"associate", "admin"}, roles)
		can, err := tx.OffererCanInvite(ctx, org, issuer)
		require.NoError(t, err)
		require.True(t, can, "the issuer is an admin of the organization and holds INVITE on it")
		return nil
	}))
}
