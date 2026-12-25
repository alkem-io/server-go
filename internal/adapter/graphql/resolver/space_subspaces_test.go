package resolver

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

// Space.subspaces lists its children by id without access checks; each child's own face decides whether it is shown, and
// first cuts the shown children, so a child without a face or without a visible one ahead of the others takes no place.
func TestSpaceSubspacesShowOnlyVisibleFacesBeforeFirst(t *testing.T) {
	parent, absent, hidden, first, second := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	space := func(id uuid.UUID, privileges ...string) *app.NodeHeader {
		handle, name := "s-"+id.String()[:8], "Space"
		return &app.NodeHeader{ID: id, Type: "space", Handle: &handle, DisplayName: &name, Privileges: privileges}
	}
	document := app.BootDocument{parent: space(parent, "READ"), hidden: space(hidden), first: space(first, "READ_META"),
		second: space(second, "READ")}
	document[parent].ChildIDs = []uuid.UUID{absent, hidden, first, second}
	list := func(limit *int) []uuid.UUID {
		children, err := (&spaceResolver{}).Subspaces(context.Background(), &model.Space{ID: parent, Document: document}, limit)
		require.NoError(t, err)
		ids := make([]uuid.UUID, 0, len(children))
		for _, child := range children {
			ids = append(ids, child.ID)
		}
		return ids
	}
	one := 1
	require.Equal(t, []uuid.UUID{first, second}, list(nil))
	require.Equal(t, []uuid.UUID{first}, list(&one))
}
