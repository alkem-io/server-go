package app

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

func CalendarICSPath(event uuid.UUID) string {
	return "/calendar/event/" + event.String() + "/ics"
}

// CalendarDownload uses the same event body and READ verdict as the page reader.
func (s *BootService) CalendarDownload(ctx context.Context, id uuid.UUID) (CalendarEvent, time.Time, error) {
	header, _, err := s.Node(ctx, id, SpaceSelection{Fields: []string{"content"}})
	if err != nil {
		return CalendarEvent{}, time.Time{}, err
	}
	if header == nil || !header.Has("READ") {
		return CalendarEvent{}, time.Time{}, domain.ErrNotFound
	}
	event, ok := header.Details.Content.(EventDocument)
	if !ok {
		return CalendarEvent{}, time.Time{}, domain.ErrNotFound
	}
	calendar, err := event.Calendar()
	return calendar, header.CreatedAt, err
}
