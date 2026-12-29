package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// TaskRow is one open task assigned to the effective viewer; Due is nil for an undated task.
type TaskRow struct {
	ID, Space uuid.UUID
	Due       *time.Time
}

type taskCursor struct {
	ID  uuid.UUID  `json:"id"`
	Due *time.Time `json:"due,omitempty"`
}

type MyTasksPage struct {
	Rows                 []TaskRow
	Headers              BootDocument
	Cursors              []string
	HasNext, HasPrevious bool
}

// MyTasks pages the viewer's open assigned tasks due first, undated last, by (due, id).
type MyTasks struct {
	Repo interface {
		ReadMyTasks(context.Context, *time.Time, *uuid.UUID, int32) ([]TaskRow, error)
	}
	Reader *SubtreeService
}

func (s *MyTasks) Page(ctx context.Context, first int, after *string, selection SpaceSelection) (*MyTasksPage, error) {
	limit, err := clampPage(&first, myTasksPageLimit)
	if err != nil {
		return nil, err
	}
	var cursor taskCursor
	var afterID *uuid.UUID
	if after != nil {
		raw, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil {
			return nil, domain.ErrInvalid
		}
		afterID = &cursor.ID
	}
	page := &MyTasksPage{HasPrevious: after != nil}
	err = s.Reader.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		rows, err := s.Repo.ReadMyTasks(ctx, cursor.Due, afterID, limit)
		if err != nil || len(rows) == 0 {
			return err
		}
		page.HasNext = len(rows) > first
		page.Rows = rows[:min(first, len(rows))]
		ids := make([]uuid.UUID, 0, 2*len(page.Rows))
		for _, row := range page.Rows {
			ids = append(ids, row.ID, row.Space)
			page.Cursors = append(page.Cursors, encodeJSONCursor(taskCursor{ID: row.ID, Due: row.Due}))
		}
		listing, err := s.Reader.Repository.ReadSubtreePage(ctx, SubtreeQuery{IDs: ids, Selection: selection}, nil, nil, len(ids))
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
