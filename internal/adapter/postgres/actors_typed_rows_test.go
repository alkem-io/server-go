package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestActorAdminTypedRowsPreserveOptionalKind(t *testing.T) {
	t.Parallel()
	admitted, created, id := true, time.Now(), uuid.New()
	row := sqlc.ListActorsAdminRow{Admitted: &admitted, ID: &id, CreatedAt: &created, Passes: true,
		EntityType: sqlc.NullAuthzEntityType{AuthzEntityType: sqlc.AuthzEntityTypeVirtualContributor, Valid: true},
		AgentKind:  sqlc.NullAuthzEntityKind{AuthzEntityKind: sqlc.AuthzEntityKindVc, Valid: true}}
	got := actorAdminRow(row)
	require.Equal(t, id, got.ID)
	require.Equal(t, "virtual_contributor", got.EntityType)
	require.NotNil(t, got.AgentKind)
	require.Equal(t, "vc", *got.AgentKind)
	row.AgentKind = sqlc.NullAuthzEntityKind{}
	require.Nil(t, actorAdminRow(row).AgentKind)
}

func TestActorAdminRefusesAViewerWithoutTheKindsAdminPrivilege(t *testing.T) {
	t.Parallel()
	store, ctx := queryBoundaryStore(t)
	_, _, _, err := store.ListActorsAdmin(ctx, app.ActorAdminFilter{Types: []app.AuthorizationEntityType{"user"}}, 1, nil)
	require.ErrorIs(t, err, domain.ErrForbidden)
}
