package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReadMyTasks(ctx context.Context, afterDue *time.Time, afterID *uuid.UUID, limit int32) ([]app.TaskRow, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.TaskRow, error) {
		rows, err := bound.q.ReadMyTasks(ctx, sqlc.ReadMyTasksParams{AfterDue: afterDue, AfterID: afterID, PageLimit: limit})
		if err != nil {
			return nil, fmt.Errorf("my tasks: %w", mapErr(err))
		}
		tasks := make([]app.TaskRow, 0, len(rows))
		for _, row := range rows {
			tasks = append(tasks, app.TaskRow{ID: row.ID, Space: row.SpaceID, Due: row.DueAt})
		}
		return tasks, nil
	})
}
