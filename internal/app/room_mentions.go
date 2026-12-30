package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type RoomMentionCandidate struct {
	DirectoryCursor
	GuestName string
}

func (d *ActorDirectory) MentionCandidates(ctx context.Context, room uuid.UUID, prefix string, first int, after *string, selection SpaceSelection) (*DirectoryPage, error) {
	_, err := clampPage(&first, mentionCandidatesPageLimit)
	if err != nil {
		return nil, err
	}
	var cursor *DirectoryCursor
	if after != nil {
		cursor, err = parseDirectoryCursor(*after)
		if err != nil {
			return nil, err
		}
	}
	page := &DirectoryPage{HasPrevious: cursor != nil, GuestNames: make(map[uuid.UUID]string)}
	err = d.Reader.WithReadScope(ctx, func(ctx context.Context) error {
		allowed, rows, hasNext, err := d.MentionRooms.RoomMentionCandidates(ctx, room, prefix, cursor, first)
		page.HasNext = hasNext
		switch {
		case err != nil:
			return err
		case !allowed:
			return domain.ErrForbidden
		case len(rows) == 0:
			return nil
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, row := range rows {
			page.Rows = append(page.Rows, row.DirectoryCursor)
			ids = append(ids, row.ID)
			if row.GuestName != "" {
				page.GuestNames[row.ID] = row.GuestName
			}
		}
		page.Headers, err = faceBatch(ctx, d.Repo, d.Reader, nil, ids, selection)
		return err
	})
	return page, err
}
