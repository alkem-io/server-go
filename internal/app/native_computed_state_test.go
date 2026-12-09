package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type stateProjection struct{ nodes []app.ProjectedNode }

func (p stateProjection) ProjectedNodes(context.Context, app.ProjectionQuery) ([]app.ProjectedNode, error) {
	return p.nodes, nil
}

func (stateProjection) WorldReadable(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error) {
	return map[uuid.UUID]bool{}, nil
}

type stateDescendants map[uuid.UUID][]uuid.UUID

func (d stateDescendants) ProjectedDescendants(context.Context, []uuid.UUID) (map[uuid.UUID][]uuid.UUID, error) {
	return d, nil
}

// Computed state serves every viewer whose verdict is Readable, joined or not (anonymous viewer, READ-but-left
// preview); unreadable rooms get none.
func TestRoomComputedStateServesReadableViewersWhetherJoinedOrNot(t *testing.T) {
	at := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	joined, previewed, hidden, child, older := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	avatar := uuid.New()
	nodes := []app.ProjectedNode{
		{ID: joined, EntityType: "forum", IsSpace: true, Name: "Joined", Readable: true, Joined: true, CreatedAt: at},
		{ID: child, EntityType: "room", Name: "Child", ProjectedParentID: &joined, Readable: true, Joined: true, CreatedAt: at},
		{ID: older, EntityType: "room", Name: "Older", ProjectedParentID: &joined, Readable: true, Joined: true, CreatedAt: at.Add(-time.Hour)},
		{ID: previewed, EntityType: "forum_category", IsSpace: true, Name: "Preview", Topic: "about", AvatarLocatorID: &avatar, AvatarReadable: true,
			Readable: true, Joined: false, ExplicitLeft: true, CreatedAt: at},
		{ID: hidden, EntityType: "space", IsSpace: true, Name: "Hidden", Readable: false, CreatedAt: at},
	}
	svc := &app.NativeComputedStateService{Projection: stateProjection{nodes}, Descendants: stateDescendants{joined: {child, older}}}
	states, err := svc.RoomComputedState(context.Background(), uuid.New(), []uuid.UUID{joined, previewed, hidden})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{older, child}, states[joined].Children, "children in creation order")
	require.Equal(t, app.RoomComputedState{IsSpace: true, Name: "Preview", Topic: "about", AvatarLocatorID: &avatar, CreatedAt: at},
		states[previewed], "a readable room the viewer has not joined still has its computed state")
	require.NotContains(t, states, hidden, "an unreadable room has none")
}
