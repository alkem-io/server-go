package postgres

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// RepairImportedGroupAdmins is temporary (#315). Remove it after the release carrying
// the sweep reaches production (#316).
func (s *Store) RepairImportedGroupAdmins(ctx context.Context, issuer uuid.UUID, logger *zap.Logger) error {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: issuer, Effective: issuer})
	var scanned, empty, tied, departed, otherAuthor int
	var granted int64
	err := writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		groups, err := bound.q.ImportedGroupsWithoutAdmins(ctx)
		if err != nil {
			return err
		}
		scanned = len(groups)
		batch := sqlc.GrantConversationRoleParams{Role: sqlc.AuthzRelationAdmin, RecheckImported: true}
		for _, room := range groups {
			switch {
			case room.FirstCount == 0:
				empty++
				for _, actor := range room.HumanMembers {
					batch.Rooms, batch.Actors = append(batch.Rooms, room.RoomID), append(batch.Actors, actor)
				}
			case room.FirstCount > 1:
				tied++
			case !room.HumanAuthor:
				otherAuthor++
			case !slices.Contains(room.HumanMembers, room.FirstAuthor):
				departed++
			default:
				batch.Rooms, batch.Actors = append(batch.Rooms, room.RoomID), append(batch.Actors, room.FirstAuthor)
			}
		}
		if len(batch.Rooms) != 0 {
			granted, err = bound.q.GrantConversationRole(ctx, batch)
		}
		return err
	})
	if err == nil && scanned != 0 {
		logger.Info("Imported group admin sweep", zap.Int("groups", scanned), zap.Int64("granted", granted),
			zap.Int("empty", empty), zap.Int("tied", tied), zap.Int("departed", departed), zap.Int("non_human_or_unresolved", otherAuthor))
	}
	return err
}
