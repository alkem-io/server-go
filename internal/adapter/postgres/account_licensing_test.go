package postgres

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

//go:embed page_queries/account_licensing.sql.tmpl
var accountLicensingSQL string

//go:embed page_queries/account_licensing_configs.sql.tmpl
var accountLicensingConfigsSQL string

func TestAccountLicensingGrantSet(t *testing.T) {
	t.Parallel()
	db := testkit.RegistryDatabase(t)
	var account uuid.UUID
	require.NoError(t, db.QueryRow(t.Context(), `SELECT
 (create_user_graph(NULL,'quota-grants@example.test','Quota','Grants','Quota grants')->>'account_id')::uuid`).Scan(&account))

	read := func(held []*string) ([]string, bool) {
		t.Helper()
		var rows []string
		var permitted bool
		err := db.QueryRow(t.Context(), `WITH licensing_subjects AS MATERIALIZED (
 SELECT $1::uuid AS id,$2::text[]::public.authz_privilege[] AS privileges
 `+strings.ReplaceAll(accountLicensingConfigsSQL, "{{.}}", "true")+accountLicensingSQL+`)
 SELECT array_agg(ROW(kind,name,permitted,available,remaining)::text ORDER BY kind,name),
  bool_or(permitted)
 FROM licensing WHERE kind IS NOT NULL`, account, held).Scan(&rows, &permitted)
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		return rows, permitted
	}
	missing, permitted := read(nil)
	require.False(t, permitted)
	empty, permitted := read([]*string{})
	require.False(t, permitted)
	require.Equal(t, missing, empty)

	readPrivilege, createPrivilege := "READ", "CREATE_SPACE"
	ordered, permitted := read([]*string{&readPrivilege, &createPrivilege})
	require.True(t, permitted)
	reordered, permitted := read([]*string{&createPrivilege, nil, &readPrivilege, &readPrivilege})
	require.True(t, permitted)
	require.Equal(t, ordered, reordered)
}
