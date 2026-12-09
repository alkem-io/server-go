package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// worldReadable is each room's anonymous READ annotation (computed history_visibility is
// world_readable exactly when has_privilege(anonymous, room, READ) holds, whoever asks), read in one batch inside the
// caller's snapshot. It is a bool per room and never content; a failure fails the read.
func (s *reading) worldReadable(ctx context.Context, rooms []uuid.UUID) (map[uuid.UUID]bool, error) {
	if len(rooms) == 0 {
		return map[uuid.UUID]bool{}, nil
	}
	public, err := s.Projection.WorldReadable(ctx, rooms)
	if err != nil {
		return nil, fmt.Errorf("anonymous READ annotation: %w", err)
	}
	return public, nil
}
