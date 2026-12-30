package app

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type ActivityRow struct {
	RowID       int64
	ID          uuid.UUID
	Type        string
	ActorID     uuid.UUID
	SubjectID   uuid.UUID
	ScopeID     uuid.UUID
	Payload     json.RawMessage
	MessageText *string
	CreatedAt   time.Time
	Visible     bool
}

type ActivityQuery struct {
	Space        *uuid.UUID
	Mine         *bool
	Roles        []string
	Types        []string
	ExcludeTypes []string
	AfterCreated *time.Time
	AfterRow     *int64
	Limit        int32
	MessageText  bool
	Total        bool // count the cursor-free readable filtered rows in the same statement
	SpaceRead    bool // require READ on Space itself in the same statement
}

type ActivityItem struct {
	ActivityRow
	Cursor string
}

type ActivityPageResult struct {
	Rows                 []ActivityItem
	Headers              BootDocument
	Start, End           *string
	HasNext, HasPrevious bool
	Total                *int
}

type activityCursor struct {
	At  time.Time `json:"t"`
	Row int64     `json:"r"`
}

type ActivityReadRepository interface {
	ReadScope
	ActivityPage(context.Context, ActivityQuery) ([]ActivityRow, int, error)
}

type ActivityRead struct {
	Repo   ActivityReadRepository
	Reader *SubtreeService
}

// Query.activity and Query.spaceActivity each name their own page maximum (#237).
const (
	ActivityPageLimit      = 500
	SpaceActivityPageLimit = 500
)

// Page reads the authorized activity rows and faces their distinct references in one batch; maxFirst is the list's maximum.
func (s *ActivityRead) Page(ctx context.Context, q ActivityQuery, selection SpaceSelection, first, maxFirst int, after *string) (*ActivityPageResult, error) {
	limit, err := clampPage(&first, maxFirst)
	if err != nil {
		return nil, err
	}
	q.Limit = limit
	if after != nil {
		var cursor activityCursor
		raw, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Row <= 0 || cursor.At.IsZero() {
			return nil, domain.ErrInvalid
		}
		q.AfterCreated, q.AfterRow = &cursor.At, &cursor.Row
	}
	page := &ActivityPageResult{HasPrevious: after != nil}
	err = s.Repo.WithReadScope(ctx, func(ctx context.Context) error {
		rows, total, err := s.Repo.ActivityPage(ctx, q)
		if err != nil {
			return fmt.Errorf("activity page: %w", err)
		}
		if q.Total {
			page.Total = &total
		}
		page.HasNext = len(rows) > first
		ids := map[uuid.UUID]struct{}{}
		for _, row := range rows[:min(first, len(rows))] {
			cursor := encodeJSONCursor(activityCursor{At: row.CreatedAt, Row: row.RowID})
			page.Start = cmp.Or(page.Start, &cursor)
			page.End = &cursor // a short or entirely masked page still advances past its candidates.
			if row.Visible {
				page.Rows = append(page.Rows, ActivityItem{row, cursor})
				ids[row.ActorID], ids[row.SubjectID], ids[row.ScopeID] = struct{}{}, struct{}{}, struct{}{}
			}
		}
		if len(ids) == 0 || selection.Fields == nil {
			return nil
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
