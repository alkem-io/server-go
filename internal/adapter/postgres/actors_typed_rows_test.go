package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestActorAdminTypedRowsPreserveOptionalKind(t *testing.T) {
	t.Parallel()
	admitted, created, id := true, time.Now(), uuid.New()
	row := sqlc.ListActorsAdminRow{Admitted: &admitted, ID: &id, CreatedAt: &created, TotalCount: 1,
		EntityType: sqlc.NullAuthzEntityType{AuthzEntityType: sqlc.AuthzEntityTypeVirtualContributor, Valid: true},
		AgentKind:  sqlc.NullAuthzEntityKind{AuthzEntityKind: sqlc.AuthzEntityKindVc, Valid: true}}
	rows, total, err := actorAdminRows([]sqlc.ListActorsAdminRow{row})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, rows, 1)
	require.Equal(t, id, rows[0].ID)
	require.Equal(t, "virtual_contributor", rows[0].EntityType)
	require.NotNil(t, rows[0].AgentKind)
	require.Equal(t, "vc", *rows[0].AgentKind)
	row.AgentKind = sqlc.NullAuthzEntityKind{}
	rows, _, err = actorAdminRows([]sqlc.ListActorsAdminRow{row})
	require.NoError(t, err)
	require.Nil(t, rows[0].AgentKind)
}

func TestActorAdminTypedRowsRequireAdmissionForEmptyPage(t *testing.T) {
	t.Parallel()
	admitted := false
	_, _, err := actorAdminRows([]sqlc.ListActorsAdminRow{{Admitted: &admitted}})
	require.ErrorIs(t, err, domain.ErrForbidden)
	admitted = true
	rows, total, err := actorAdminRows([]sqlc.ListActorsAdminRow{{Admitted: &admitted, TotalCount: 3}})
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Equal(t, 3, total, "an empty continuation keeps the control row's total")
}
