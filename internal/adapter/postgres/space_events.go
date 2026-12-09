package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReadSpaceEventWindow(ctx context.Context, window app.SpaceEventWindow, afterAt *time.Time, afterID *uuid.UUID, limit int32) ([]app.SpaceEventRow, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.SpaceEventRow, error) {
		rows, err := bound.q.ReadSpaceEventWindow(ctx, sqlc.ReadSpaceEventWindowParams{Space: window.Space,
			FromAt: window.From, ToAt: window.To, IncludeSubspaces: window.IncludeChildren,
			AfterAt: afterAt, AfterID: afterID, PageLimit: limit})
		if err != nil {
			return nil, fmt.Errorf("calendar window: %w", mapErr(err))
		}
		events := make([]app.SpaceEventRow, 0, len(rows))
		for _, row := range rows {
			events = append(events, app.SpaceEventRow{ID: row.ID, Space: row.SpaceID, Starts: row.Starts})
		}
		return events, nil
	})
}
