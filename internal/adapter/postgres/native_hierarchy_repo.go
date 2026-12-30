package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

var _ app.HierarchyTreeRepository = (*Store)(nil)

// NativeHierarchy implements app.NativeHierarchyRepository over entity_subtree.
func (s *Store) NativeHierarchy() *NativeHierarchyRepo { return &NativeHierarchyRepo{s: s} }

type NativeHierarchyRepo struct{ s *Store }

func (r *NativeHierarchyRepo) ProjectedDescendants(ctx context.Context, roots []uuid.UUID) (map[uuid.UUID][]uuid.UUID, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]uuid.UUID, error) {
		rows, err := bound.q.ProjectedDescendants(ctx, roots)
		if err != nil {
			return nil, fmt.Errorf("projected descendants: %w", err)
		}
		out := make(map[uuid.UUID][]uuid.UUID, len(roots))
		for _, row := range rows {
			out[row.Root] = append(out[row.Root], row.ID)
		}
		return out, nil
	})
}

// HierarchyRoot reads the root and the anchor below it as the bound actor sees them; an unreadable root has no row.
func (s *Store) HierarchyRoot(ctx context.Context, actor, root uuid.UUID, anchor *uuid.UUID) ([]app.HierarchyNode, error) {
	if bound := app.VerdictActor(ctx); bound == uuid.Nil || bound != actor {
		return nil, domain.ErrForbidden
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.HierarchyNode, error) {
		rows, err := bound.q.NativeHierarchyRoot(ctx, sqlc.NativeHierarchyRootParams{
			RootID: root, AnchorID: anchor, Anonymous: actor == entity.AnonymousActorID, SpaceTypes: bound.registry.matrixSpaceTypes,
		})
		if err != nil {
			return nil, fmt.Errorf("read hierarchy root: %w", mapErr(err))
		}
		nodes := make([]app.HierarchyNode, len(rows))
		for i, row := range rows {
			nodes[i] = app.HierarchyNode{ID: row.ID, SpaceParent: row.SpaceParent, CreatedAt: row.CreatedAt, IsSpace: row.IsSpace,
				IsRoot: row.IsRoot, Projected: row.Projected, Readable: row.Readable, Joined: row.Joined}
		}
		return nodes, nil
	})
}

// HierarchySpaces reads the Matrix spaces whose nearest space above is one of parents, with their READ verdict.
func (s *Store) HierarchySpaces(ctx context.Context, actor uuid.UUID, parents []uuid.UUID) ([]app.HierarchyNode, error) {
	if bound := app.VerdictActor(ctx); bound == uuid.Nil || bound != actor {
		return nil, domain.ErrForbidden
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.HierarchyNode, error) {
		through := bound.registry.matrixSpacePath
		params := sqlc.NativeHierarchySpacesParams{Through: through, SpaceTypes: bound.registry.matrixSpaceTypes}
		for _, parent := range parents {
			for _, t := range through {
				params.Parents, params.Types = append(params.Parents, parent), append(params.Types, t)
			}
		}
		rows, err := bound.q.NativeHierarchySpaces(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("read hierarchy spaces: %w", mapErr(err))
		}
		nodes := make([]app.HierarchyNode, len(rows))
		for i, row := range rows {
			nodes[i] = app.HierarchyNode{ID: row.ID, SpaceParent: row.Parent, CreatedAt: row.CreatedAt, IsSpace: true, Projected: true,
				Readable: row.Readable, Joined: actor != entity.AnonymousActorID}
		}
		return nodes, nil
	})
}

// HierarchyRooms reads one span of the groups' rooms: the rooms the reader sees and how many the span read.
func (s *Store) HierarchyRooms(ctx context.Context, query app.HierarchyRoomsQuery) (app.HierarchyRoomSpan, error) {
	if bound := app.VerdictActor(ctx); bound == uuid.Nil || bound != query.ActorID || len(query.Groups) != len(query.Owners) {
		return app.HierarchyRoomSpan{}, domain.ErrForbidden
	}
	params := sqlc.NativeHierarchyRoomsParams{Groups: query.Groups, Owners: make([]int64, len(query.Owners))}
	for i, owner := range query.Owners {
		params.Owners[i] = int64(owner)
	}
	if after := query.After; after != nil {
		owner := int64(after.Owner)
		params.AfterOwner, params.AfterCreated, params.AfterID = &owner, &after.CreatedAt, &after.ID
	}
	if query.Limit > 0 {
		span := int64(query.Limit)
		params.Span = &span
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.HierarchyRoomSpan, error) {
		params.Through = bound.registry.matrixRoomPath
		rows, err := bound.q.NativeHierarchyRooms(ctx, params)
		if err != nil {
			return app.HierarchyRoomSpan{}, fmt.Errorf("read hierarchy rooms: %w", mapErr(err))
		}
		var span app.HierarchyRoomSpan
		for _, row := range rows {
			node := app.HierarchyNode{ID: row.ID, CreatedAt: row.CreatedAt, Owner: int(row.Owner), Projected: true, Readable: row.Visible, Joined: row.Visible}
			if row.Visible {
				span.Rooms = append(span.Rooms, node)
			}
			span.Last, span.Read = &node, int(row.Scanned)
		}
		return span, nil
	})
}
