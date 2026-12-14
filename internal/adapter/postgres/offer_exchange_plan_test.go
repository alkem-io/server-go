package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestOfferExchangeReadsTheEntryRoleAndTheIssuerStanding runs the statements an exchange of a link to an organization's Admin
// uses for admission, entry-role holding, issuer standing and capacity, so the plan guard audits them.
func TestOfferExchangeReadsTheEntryRoleAndTheIssuerStanding(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := t.Context()
	var issuer, bearer, org uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'offer-issuer@fixture.invalid','Offer','Issuer','Offer issuer')->>'user_id')::uuid`).Scan(&issuer))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'offer-bearer@fixture.invalid','Offer','Bearer','Offer bearer')->>'user_id')::uuid`).Scan(&bearer))
	_, err := pool.Exec(ctx, `UPDATE credential_allowed_role SET entry_modes=ARRAY['invite']::authz_entry_mode[] WHERE resource_type='organization' AND role::text='admin' AND resource_id IS NULL`)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('offer-plan-org','Offer plan org',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, issuer).Scan(&org))
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'admin'),($3,$2,'associate')`, issuer, org, bearer)
	require.NoError(t, err)

	require.NoError(t, store.WithOfferExchange(ctx, func(ctx context.Context, tx app.OfferTransaction) error {
		offer := app.Offer{ID: uuid.Must(uuid.NewV7()), Target: org, Issuer: issuer,
			Role: credential.RoleAdmin, CreatedAt: time.Now()}
		require.NoError(t, tx.InsertOffer(ctx, offer))
		admission, err := tx.OfferAdmission(ctx, org, offer.Role)
		require.NoError(t, err)
		require.Equal(t, credential.Role("associate"), admission.EntryRole, "the entry role of the target comes with the offered role")
		state, err := tx.OfferGrantState(ctx, bearer, offer, admission.EntryRole)
		require.NoError(t, err)
		require.Equal(t, app.OfferGrantState{EntryHeld: true}, state)
		extra, err := tx.OfferedRoleAdmission(ctx, bearer, offer)
		require.NoError(t, err)
		require.True(t, extra.CanInvite, "the issuer is an admin of the organization and holds INVITE on it")
		require.True(t, extra.Declared)
		require.Equal(t, app.MembershipRoleUsage{Limit: 6, Limited: true, Usage: 1}, extra.Usage)
		return nil
	}))
}
