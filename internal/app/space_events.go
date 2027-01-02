package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const SpaceEventsLimit = 500

type SpaceEventWindow struct {
	Space           uuid.UUID
	From, To        *time.Time
	IncludeChildren bool
}

type SpaceEventRow struct {
	ID, Space uuid.UUID
	Starts    time.Time
}

type spaceEventCursor struct {
	ID     uuid.UUID `json:"id"`
	Starts time.Time `json:"starts"`
	Window string    `json:"window"`
}

type SpaceEventPage struct {
	Rows                 []SpaceEventRow
	Headers              BootDocument
	Cursors              []string
	HasNext, HasPrevious bool
}

type SpaceEvents struct {
	Repo interface {
		ReadSpaceEventWindow(context.Context, SpaceEventWindow, *time.Time, *uuid.UUID, int32) ([]SpaceEventRow, error)
	}
	Reader *SubtreeService
}

func (s *SpaceEvents) Page(ctx context.Context, window SpaceEventWindow, first int, after *string, selection SpaceSelection) (*SpaceEventPage, error) {
	if first < 1 {
		return nil, domain.ErrInvalid
	}
	first = min(first, SpaceEventsLimit) // a larger page is served as a full page of the maximum, never refused
	if window.From != nil {
		window.From = new(window.From.UTC())
	}
	if window.To != nil {
		window.To = new(window.To.UTC())
	}
	key, err := json.Marshal(window)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(key))
	var afterTime *time.Time
	var afterID *uuid.UUID
	if after != nil {
		cursor, err := parseSpaceEventCursor(*after, fingerprint)
		if err != nil {
			return nil, err
		}
		afterTime, afterID = &cursor.Starts, &cursor.ID
	}
	limit := int32(first + 1) // #nosec G115 -- first is at most SpaceEventsLimit above.
	page := &SpaceEventPage{HasPrevious: after != nil}
	err = s.Reader.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		rows, err := s.Repo.ReadSpaceEventWindow(ctx, window, afterTime, afterID, limit)
		if err != nil || len(rows) == 0 {
			return err
		}
		page.HasNext = len(rows) > first
		page.Rows = rows[:min(first, len(rows))]
		ids := make(map[uuid.UUID]struct{}, len(page.Rows))
		for _, row := range page.Rows {
			ids[row.ID], ids[row.Space] = struct{}{}, struct{}{}
			page.Cursors = append(page.Cursors, encodeJSONCursor(spaceEventCursor{ID: row.ID, Starts: row.Starts, Window: fingerprint}))
		}
		listing, err := s.Reader.Repository.ReadSubtreePage(ctx, SubtreeQuery{IDs: slices.Collect(maps.Keys(ids)), Selection: selection}, nil, nil, len(ids))
		if err != nil {
			return err
		}
		page.Headers = listing.Headers
		return s.Reader.loadPageFaces(ctx, listing, selection, nil)
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func parseSpaceEventCursor(value, fingerprint string) (spaceEventCursor, error) {
	var cursor spaceEventCursor
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil || cursor.Starts.IsZero() || cursor.Window != fingerprint {
		return cursor, domain.ErrInvalid
	}
	return cursor, nil
}
