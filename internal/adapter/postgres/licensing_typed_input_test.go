package postgres

import (
	"os"
	"regexp"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNewAuthzPlanOwnerArrayUsesTypedInput(t *testing.T) {
	t.Parallel()
	pool := testkit.EmptyDatabase(t)
	ctx := t.Context()
	schema, err := os.ReadFile("../../../db/schema.sql")
	require.NoError(t, err)
	vocabulary, err := os.ReadFile("../../../integration/authz/vocabulary.sql")
	require.NoError(t, err)
	ddl := string(vocabulary)
	for _, name := range []string{"license_plan", "plan_entitlement"} {
		table := regexp.MustCompile(`(?ms)CREATE TABLE ` + name + ` \(.*?^\);`).Find(schema)
		require.NotEmpty(t, table)
		ddl += string(table) + "\n"
	}
	ddl += `ALTER TABLE license_plan ALTER COLUMN auto_assign_to DROP DEFAULT;
ALTER TABLE license_plan ALTER COLUMN auto_assign_to TYPE authz_entity_type[] USING auto_assign_to::authz_entity_type[];
ALTER TABLE license_plan ALTER COLUMN auto_assign_to SET DEFAULT '{}'::authz_entity_type[];`
	_, err = pool.Exec(ctx, ddl)
	require.NoError(t, err)
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	// This data-only fixture has no serving bootstrap. The shared retained
	// connection owner registers the same root before real bound callbacks.
	types, err := conn.Conn().LoadTypes(ctx, []string{"public._authz_entity_type"})
	require.NoError(t, err)
	conn.Conn().TypeMap().RegisterTypes(types)
	q := sqlc.New(conn)
	input := app.UpsertPlanInput{Name: "typed-owner", Scope: "account", AutoAssignTo: []string{"user", "organization"}}
	id, err := writeLicensePlan(ctx, q, input)
	require.NoError(t, err)
	rows, err := q.GetPlanByID(ctx, id)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	plan := planFromRow(rows[0].LicensePlan)
	require.Equal(t, app.AuthorizationEntityType("account"), plan.Scope)
	require.Equal(t, input.AutoAssignTo, plan.AutoAssignTo)
	all, err := q.GetPlans(ctx, sqlc.NullAuthzEntityType{})
	require.NoError(t, err)
	require.Len(t, all, 1)
	matching, err := q.GetPlans(ctx, sqlc.NullAuthzEntityType{AuthzEntityType: sqlc.AuthzEntityTypeAccount, Valid: true})
	require.NoError(t, err)
	require.Len(t, matching, 1)
	require.Equal(t, sqlc.AuthzEntityTypeAccount, matching[0].LicensePlan.Scope)
	other, err := q.GetPlans(ctx, sqlc.NullAuthzEntityType{AuthzEntityType: sqlc.AuthzEntityTypeSpace, Valid: true})
	require.NoError(t, err)
	require.Empty(t, other)
	input.ID, input.AutoAssignTo = &id, []string{"organization"}
	updated, err := writeLicensePlan(ctx, q, input)
	require.NoError(t, err)
	require.Equal(t, id, updated)
	rows, err = q.GetPlanByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []sqlc.AuthzEntityType{sqlc.AuthzEntityTypeOrganization}, rows[0].LicensePlan.AutoAssignTo)
	input.AutoAssignTo = []string{"not-a-declared-owner"}
	_, err = writeLicensePlan(ctx, q, input)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "22P02", pgErr.Code)
	rows, err = q.GetPlanByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []sqlc.AuthzEntityType{sqlc.AuthzEntityTypeOrganization}, rows[0].LicensePlan.AutoAssignTo)
	input.AutoAssignTo = nil
	_, err = writeLicensePlan(ctx, q, input)
	require.NoError(t, err)
	rows, err = q.GetPlanByID(ctx, id)
	require.NoError(t, err)
	require.Empty(t, rows[0].LicensePlan.AutoAssignTo)
}
