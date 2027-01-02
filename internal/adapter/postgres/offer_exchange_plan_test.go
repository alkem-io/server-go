package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestOfferExchangeReadsTheEntryRoleAndTheIssuerStanding runs the statements an exchange of a link to an organization's Admin
// uses to find the link, admit it and read, before any write, the bearer's entry role, both roles' capacity and the
// issuer's standing, so the plan guard audits them.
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
		hash := sha256.Sum256([]byte("offer-plan"))
		offer := app.Offer{ID: uuid.Must(uuid.NewV7()), Target: org, Issuer: issuer,
			Role: credential.RoleAdmin, CreatedAt: time.Now(), TokenHash: hash}
		require.NoError(t, tx.InsertOffer(ctx, offer))
		found, err := tx.FindOffer(ctx, app.OfferLookup{Hash: hash[:]})
		require.NoError(t, err)
		require.Equal(t, offer.ID, found.ID)
		admission, err := tx.OfferAdmission(ctx, org, offer.Role)
		require.NoError(t, err)
		require.Equal(t, credential.Role("associate"), admission.EntryRole, "the entry role of the target comes with the offered role")
		state, err := tx.OfferGrantState(ctx, bearer, offer, "invite", admission.EntryRole, true)
		require.NoError(t, err)
		require.True(t, state.EntryHeld)
		require.True(t, state.CanInvite, "the issuer is an admin of the organization and holds INVITE on it")
		require.Equal(t, app.OfferRoleCapacity{Admitted: true, Usage: app.MembershipRoleUsage{Limit: 6, Limited: true, Usage: 1}}, state.Offered)
		require.True(t, state.Entry.Admitted)

		// The issuer redeeming their own link gets the entry role alone: the offered role's capacity is not read.
		own, err := tx.OfferGrantState(ctx, issuer, offer, "invite", admission.EntryRole, false)
		require.NoError(t, err)
		require.Equal(t, app.OfferRoleCapacity{}, own.Offered)
		require.True(t, own.Entry.Admitted)

		// A bearer who already holds the link's grant is answered without reading any capacity, as develop's first read did.
		db := tx.(*offerTransaction).db
		_, err = db.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,granted_via) VALUES($1,$2,'admin',$3)`, bearer, org, offer.ID)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `SET LOCAL track_functions='all'`)
		require.NoError(t, err)
		selections := func() (calls int64) {
			require.NoError(t, db.QueryRow(ctx, `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions
 WHERE funcname='authz_credential_role_selection'`).Scan(&calls))
			return calls
		}
		before := selections()
		again, err := tx.OfferGrantState(ctx, bearer, offer, "invite", admission.EntryRole, true)
		require.NoError(t, err)
		require.True(t, again.Held)
		require.Equal(t, before, selections(), "a held grant reads no capacity")
		return nil
	}))
}

// A redemption reads everything it decides on in one statement before it writes: a link to the Admin role, which also
// gives the entry role, costs the lookup, the admission, the issuer binding, that read and the two grants; an Associate
// link the lookup, the admission, the read and its grant.
func TestOfferExchangeDecidesInOneReadBeforeItWrites(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = QueryTracer(false)
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	ctx := t.Context()
	user := func(name string) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1||'@fixture.invalid','Offer','User',$1)->>'user_id')::uuid`,
			name).Scan(&id))
		return id
	}
	issuer := user("offer-cost-issuer")
	_, err = pool.Exec(ctx, `UPDATE credential_allowed_role SET entry_modes=ARRAY['invite']::authz_entry_mode[] WHERE resource_type='organization' AND role::text='admin' AND resource_id IS NULL`)
	require.NoError(t, err)
	var org uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization('offer-cost-org','Offer cost org',p_created_by=>$1,p_creator_roles=>false)->>'organization_id')::uuid`, issuer).Scan(&org))
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'admin')`, issuer, org)
	require.NoError(t, err)
	svc := app.OfferService{Repository: store}
	redeem := func(role credential.Role, bearer uuid.UUID) (queries, controls int, held []string) {
		secret := []byte(uuid.NewString()[:32])
		require.NoError(t, store.WithOfferExchange(ctx, func(ctx context.Context, tx app.OfferTransaction) error {
			return tx.InsertOffer(ctx, app.Offer{ID: uuid.Must(uuid.NewV7()), Target: org, Issuer: issuer, Role: role,
				CreatedAt: time.Now(), TokenHash: sha256.Sum256(secret)})
		}))
		stats := &app.SQLStats{}
		bound := app.WithSQLStats(app.WithActor(ctx, app.ActorContext{Requester: bearer, Effective: bearer}), stats)
		_, err := svc.Exchange(bound, base64.RawURLEncoding.EncodeToString(secret), uuid.Nil)
		require.NoError(t, err)
		require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(role::text ORDER BY role::text) FROM credential WHERE actor_id=$1 AND resource_id=$2`,
			bearer, org).Scan(&held))
		queries, _ = stats.Snapshot()
		return queries, stats.Controls(), held
	}
	queries, controls, held := redeem(credential.RoleAdmin, user("offer-cost-admin"))
	require.Equal(t, []string{"admin", "associate"}, held)
	require.Equal(t, 6, queries, "lookup, admission, issuer binding, the decision read and two grants")
	require.Equal(t, 2, controls)
	queries, _, held = redeem("associate", user("offer-cost-associate"))
	require.Equal(t, []string{"associate"}, held)
	require.Equal(t, 4, queries, "lookup, admission, the decision read and the grant")
}

// The link and picker statements read the role's declarations by their key (type and role) and the guest gate's facts
// by entity, in the forced generic plan with sequential scans disabled; the picker reads no declarations itself
// (server-go#132, #147).
func TestOfferAndPickerStatementsReadDeclarationsByKey(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, `SET enable_seqscan=off`)
	require.NoError(t, err)
	defer func() { _, _ = conn.Exec(context.Background(), `RESET enable_seqscan`) }()
	scans := func(query, relation string) (conds []string) {
		plan, err := explainGeneric(ctx, conn.Conn(), query)
		require.NoError(t, err)
		var walk func(planNode)
		walk = func(n planNode) {
			if n.Relation == relation {
				conds = append(conds, n.IndexCond+n.RecheckCond)
			}
			for _, child := range n.Children {
				walk(child)
			}
		}
		walk(plan)
		return conds
	}
	for _, query := range []string{sqlc.OfferAdmission, sqlc.RoleGrantPrivileges} {
		conds := scans(query, "credential_allowed_role")
		require.NotEmpty(t, conds)
		for _, cond := range conds {
			require.Contains(t, cond, "resource_type =", query)
			require.Contains(t, cond, "role)::authz_relation =", query)
		}
	}
	facts := scans(sqlc.OfferAdmission, "entity_fact")
	require.NotEmpty(t, facts, "the guest gate reads the ancestors' facts")
	for _, cond := range facts {
		require.Contains(t, cond, "entity_id =", "the guest gate reads each ancestor's fact by key")
	}
	require.Empty(t, scans(sqlc.DirectCandidates, "credential_allowed_role"), "the role name is cast, not looked up among every declaration")
	require.Len(t, scans(sqlc.DirectCandidates, "entity_type_config"), 1, "the resource's type, once: the actor kinds are the registry's")
}
