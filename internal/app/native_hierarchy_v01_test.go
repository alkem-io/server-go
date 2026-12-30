package app

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type rootedProjection struct {
	query    func(ProjectionQuery) ([]ProjectedNode, error)
	readable func([]uuid.UUID) (map[uuid.UUID]bool, error)
}

func (p rootedProjection) ProjectedNodes(_ context.Context, query ProjectionQuery) ([]ProjectedNode, error) {
	return p.query(query)
}

func (p rootedProjection) WorldReadable(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	if p.readable == nil {
		return nil, errors.New("unexpected public annotation")
	}
	return p.readable(ids)
}

type rootedTree struct {
	spaces func(actor, root uuid.UUID) ([]HierarchyNode, error)
}

func (t rootedTree) HierarchyRoot(_ context.Context, actor, root uuid.UUID, _ *uuid.UUID) ([]HierarchyNode, error) {
	return t.spaces(actor, root)
}

func (t rootedTree) HierarchyBelow(uuid.UUID) HierarchyBelow { return t }

func (rootedTree) Spaces(context.Context, []uuid.UUID) ([]HierarchyNode, error) {
	return nil, errors.New("unexpected space read")
}

func (rootedTree) Rooms(context.Context, HierarchyRoomsQuery) ([]HierarchyNode, error) {
	return nil, errors.New("unexpected room read")
}

func TestNativeV01HierarchyBindsRequestedRootBeforeDiscovery(t *testing.T) {
	viewer, root := uuid.New(), uuid.New()
	ctx := WithActor(context.Background(), ActorContext{Requester: viewer, Effective: viewer})
	frames, calls := 0, 0
	tree := rootedTree{spaces: func(actor, requested uuid.UUID) ([]HierarchyNode, error) {
		frames++
		require.Equal(t, viewer, actor)
		require.Equal(t, root, requested, "the frame is read below the requested root")
		return []HierarchyNode{{ID: root, IsRoot: true, Projected: true, Readable: true}}, nil
	}}
	projection := NativeProjectionService{Repository: rootedProjection{query: func(query ProjectionQuery) ([]ProjectedNode, error) {
		calls++
		require.Equal(t, viewer, query.ActorID)
		require.Nil(t, query.RootID)
		require.Equal(t, []uuid.UUID{root}, query.IDs, "hierarchy never requests platform-wide discovery")
		return []ProjectedNode{{ID: root, EntityType: "space", Readable: true}}, nil
	}, readable: func(ids []uuid.UUID) (map[uuid.UUID]bool, error) {
		require.Equal(t, []uuid.UUID{root}, ids)
		return map[uuid.UUID]bool{root: true}, nil
	}}}
	hierarchy := NativeHierarchyService{Tree: tree, Projection: &projection, Membership: membershipRepositoryFunc(func(_ context.Context, query RoomMembershipQuery) ([]RoomMembership, error) {
		require.Equal(t, []uuid.UUID{root}, query.RoomIDs)
		return []RoomMembership{{RoomID: root, Readable: true}}, nil
	})}
	page, err := hierarchy.Hierarchy(ctx, HierarchyQuery{ActorID: viewer, RootID: root})
	require.NoError(t, err)
	require.Len(t, page.Rooms, 1)
	require.Equal(t, root, page.Rooms[0].Node.ID)
	require.True(t, page.Rooms[0].WorldReadable)
	require.Equal(t, 1, frames)
	require.Equal(t, 1, calls)
}

func TestNativeV01RootedAnonymousProjectionKeepsBoundIdentity(t *testing.T) {
	root := uuid.New()
	calls := 0
	projection := NativeProjectionService{Repository: rootedProjection{query: func(query ProjectionQuery) ([]ProjectedNode, error) {
		calls++
		require.Equal(t, &root, query.RootID)
		return nil, nil
	}}}
	ctx := WithActor(context.Background(), ActorContext{Anonymous: true})
	query := ProjectionQuery{ActorID: entity.AnonymousActorID, RootID: &root}
	_, err := projection.ProjectedNodes(ctx, query)
	require.NoError(t, err)
	_, err = projection.ProjectedNodes(context.Background(), query)
	require.ErrorIs(t, err, domain.ErrForbidden)
	query.RootID = nil
	_, err = projection.ProjectedNodes(ctx, query)
	require.ErrorIs(t, err, domain.ErrForbidden, "anonymous callers cannot discover the platform")
	zero := uuid.Nil
	query.RootID = &zero
	_, err = projection.ProjectedNodes(ctx, query)
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.Equal(t, 1, calls, "a supplied root cannot replace the bound actor identity")
}
