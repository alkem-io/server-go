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

// HierarchyBelow opens the reader of one hierarchy request's tree below the root, for the actor.
func (s *Store) HierarchyBelow(actor uuid.UUID) app.HierarchyBelow {
	return &hierarchyBelow{s: s, actor: actor, groups: map[uuid.UUID][]uuid.UUID{}, kids: map[uuid.UUID][]app.HierarchyNode{}}
}

// hierarchyBelow keeps the collapse to itself: the spaces the reader cannot see are walked through and recorded with the
// visible space they collapse into, and only visible spaces and rooms leave it.
type hierarchyBelow struct {
	s      *Store
	actor  uuid.UUID
	groups map[uuid.UUID][]uuid.UUID         // a visible space walked: itself and the hidden spaces that collapse into it
	kids   map[uuid.UUID][]app.HierarchyNode // a visible space walked: the visible spaces that hang under it
}

// Spaces reads the visible Matrix spaces that hang under each of parents in the collapsed projection: the spaces
// directly below each parent, then below each hidden one found, a statement per level, until no hidden space is left.
func (h *hierarchyBelow) Spaces(ctx context.Context, parents []uuid.UUID) ([]app.HierarchyNode, error) {
	if bound := app.VerdictActor(ctx); bound == uuid.Nil || bound != h.actor {
		return nil, domain.ErrForbidden
	}
	groups, owner := map[uuid.UUID][]uuid.UUID{}, map[uuid.UUID]uuid.UUID{}
	var frontier []uuid.UUID
	for _, p := range parents {
		if _, walked := h.groups[p]; !walked && groups[p] == nil {
			groups[p], owner[p] = []uuid.UUID{p}, p
			frontier = append(frontier, p)
		}
	}
	kids := map[uuid.UUID][]app.HierarchyNode{}
	for len(frontier) > 0 {
		rows, err := h.spaces(ctx, frontier)
		if err != nil {
			return nil, err
		}
		frontier = nil
		for _, row := range rows {
			o := owner[row.Parent]
			if row.Readable && h.actor != entity.AnonymousActorID {
				kids[o] = append(kids[o], app.HierarchyNode{ID: row.ID, SpaceParent: o, CreatedAt: row.CreatedAt, IsSpace: true,
					Projected: true, Readable: true, Joined: true})
				continue
			}
			owner[row.ID], groups[o] = o, append(groups[o], row.ID)
			frontier = append(frontier, row.ID)
		}
	}
	for p, group := range groups {
		h.groups[p], h.kids[p] = group, kids[p]
	}
	var out []app.HierarchyNode
	for _, p := range parents {
		out = append(out, h.kids[p]...)
	}
	return out, nil
}

// spaces reads the Matrix spaces whose nearest space above is one of parents, with their READ verdict.
func (h *hierarchyBelow) spaces(ctx context.Context, parents []uuid.UUID) ([]sqlc.NativeHierarchySpacesRow, error) {
	return readValue(ctx, h.s, func(ctx context.Context, bound *BoundStore) ([]sqlc.NativeHierarchySpacesRow, error) {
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
		return rows, nil
	})
}

// Rooms reads the visible rooms that hang under parents, in hierarchy order after the keyset: at most query.Limit of
// them in app.CollectPage rounds (all of them in one read when 0). The scan position stays in the round, so a room the
// reader cannot see never leaves the store.
func (h *hierarchyBelow) Rooms(ctx context.Context, query app.HierarchyRoomsQuery) ([]app.HierarchyNode, error) {
	if _, err := h.Spaces(ctx, query.Parents); err != nil {
		return nil, err
	}
	var params sqlc.NativeHierarchyRoomsParams
	for i, parent := range query.Parents {
		for _, group := range h.groups[parent] {
			params.Groups, params.Owners = append(params.Groups, group), append(params.Owners, int64(query.First+i))
		}
	}
	if after := query.After; after != nil {
		owner := int64(after.Owner)
		params.AfterOwner, params.AfterCreated, params.AfterID = &owner, &after.CreatedAt, &after.ID
	}
	read := func(ctx context.Context) (app.RoundRead[app.HierarchyNode], error) {
		rows, err := readValue(ctx, h.s, func(ctx context.Context, bound *BoundStore) ([]sqlc.NativeHierarchyRoomsRow, error) {
			params.Through = bound.registry.matrixRoomPath
			return bound.q.NativeHierarchyRooms(ctx, params)
		})
		if err != nil {
			return app.RoundRead[app.HierarchyNode]{}, fmt.Errorf("read hierarchy rooms: %w", mapErr(err))
		}
		out := app.RoundRead[app.HierarchyNode]{Read: len(rows)}
		for _, row := range rows {
			if row.Visible {
				out.Rows = append(out.Rows, app.HierarchyNode{ID: row.ID, CreatedAt: row.CreatedAt, Owner: int(row.Owner), Projected: true,
					Readable: true, Joined: true})
			}
		}
		if len(rows) > 0 { // the scan position, the last room read whether seen or not, moves the next round only
			last := rows[len(rows)-1]
			params.AfterOwner, params.AfterCreated, params.AfterID = &last.Owner, &last.CreatedAt, &last.ID
		}
		return out, nil
	}
	if query.Limit == 0 {
		all, err := read(ctx)
		return all.Rows, err
	}
	rooms, _, err := app.CollectPage(ctx, query.Limit, func(ctx context.Context, span int) (app.RoundRead[app.HierarchyNode], error) {
		n := int64(span)
		params.Span = &n
		return read(ctx)
	})
	return rooms, err
}
