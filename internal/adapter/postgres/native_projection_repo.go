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

var _ app.NativeSyncProfiles = (*nativeSyncProfiles)(nil)
var _ app.NativeProjectionRepository = (*Store)(nil)

// WithMatrixContentExclusions scopes stock Matrix discovery without limiting the web client's explicit room reads.
func (s *Store) WithMatrixContentExclusions(categories []string) *Store {
	configured := *s
	configured.excludedMatrixContentCategories = categories
	return &configured
}

func (s *Store) ProjectedNodes(ctx context.Context, query app.ProjectionQuery) ([]app.ProjectedNode, error) {
	actor := app.VerdictActor(ctx)
	anonymous := actor == entity.AnonymousActorID
	if actor == uuid.Nil || actor != query.ActorID || anonymous && query.RootID == nil && query.IDs == nil {
		return nil, domain.ErrForbidden
	}
	var excluded []string
	if identity, ok := app.MessageIdentityFrom(ctx); ok && identity.Authority == app.MessageAuthorityBearer {
		excluded = s.excludedMatrixContentCategories
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.ProjectedNode, error) {
		rows, err := bound.q.NativeProjectedNodes(ctx, sqlc.NativeProjectedNodesParams{
			RootID: query.RootID, NodeIds: query.IDs, Anonymous: anonymous, ConversationRooms: query.ConversationRooms,
			ExcludedContentCategories: excluded,
			SpaceTypes:                bound.registry.matrixSpaceTypes, FieldTypes: bound.registry.matrixFieldTypes,
			SpaceFields: bound.registry.matrixFields, SpaceFieldPrivileges: bound.registry.matrixPrivileges,
		})
		if err != nil {
			return nil, fmt.Errorf("read native projected nodes: %w", mapErr(err))
		}
		nodes := make([]app.ProjectedNode, 0, len(rows))
		for _, row := range rows {
			node := app.ProjectedNode{
				ID: row.ID, EntityType: row.EntityType, IsSpace: row.IsSpace, Kind: row.Kind,
				OwnerID: row.ParentID, Name: row.Name, Topic: row.Topic, CreatedAt: row.CreatedAt,
				Readable: true, Joined: row.Joined,
			}
			if node.IsSpace {
				node.OwnerID = node.ID
			}
			if row.ProjectedParent != uuid.Nil {
				node.ProjectedParentID = &row.ProjectedParent
			}
			if row.OwningSpace != uuid.Nil {
				node.OwningSpaceID = &row.OwningSpace
			}
			if row.AvatarLocator != uuid.Nil {
				node.AvatarLocatorID, node.AvatarReadable = &row.AvatarLocator, true
			}
			nodes = append(nodes, node)
		}
		return nodes, nil
	})
}

type nativeSyncProfiles struct{ s *Store }

func (s *Store) NativeSyncProfiles() app.NativeSyncProfiles { return &nativeSyncProfiles{s} }

// Profiles reads the members' actor faces (display name, avatar locator) in the one page statement; a hidden actor has none.
func (r *nativeSyncProfiles) Profiles(ctx context.Context, viewer uuid.UUID, actors []uuid.UUID) (map[uuid.UUID]app.SyncProfile, error) {
	if viewer != app.VerdictActor(ctx) {
		return nil, domain.ErrForbidden
	}
	profiles := make(map[uuid.UUID]app.SyncProfile, len(actors))
	if len(actors) == 0 {
		return profiles, nil
	}
	listing, err := r.s.ReadSubtreePage(ctx, app.SubtreeQuery{Actors: actors,
		Selection: app.SpaceSelection{Fields: []string{}, Can: []string{}, ActorFields: []string{"displayName", "avatar"}}}, nil, nil, 1)
	if err != nil {
		return nil, fmt.Errorf("read native actor faces: %w", err)
	}
	for _, id := range actors {
		n := listing.Headers.Actor(id)
		if !n.FaceVisible() {
			continue
		}
		face := app.SyncProfile{}
		if n.DisplayName != nil {
			face.DisplayName = *n.DisplayName
		}
		face.AvatarLocatorID = n.Details.AvatarLocatorID
		profiles[id] = face
	}
	return profiles, nil
}

func (s *Store) WorldReadable(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	if ids == nil {
		return nil, domain.ErrForbidden
	}
	readable := make(map[uuid.UUID]bool, len(ids))
	if err := s.WithReadTransaction(ctx, func(ctx context.Context, scoped *BoundStore) error {
		rows, err := scoped.q.GetNativeWorldReadable(ctx, ids)
		if err != nil {
			return fmt.Errorf("read native world readability: %w", mapErr(err))
		}
		for _, row := range rows {
			readable[row.RoomID] = row.Allowed
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return readable, nil
}
