package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ActivityPage(ctx context.Context, q app.ActivityQuery) ([]app.ActivityRow, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.ActivityRow, error) {
		rows, err := bound.q.ReadActivityPage(ctx, sqlc.ReadActivityPageParams{
			Space: q.Space, Roles: q.Roles, Mine: q.Mine, Types: q.Types, ExcludeTypes: q.ExcludeTypes,
			AfterCreated: q.AfterCreated, AfterRow: q.AfterRow, PageLimit: q.Limit,
		})
		if err != nil {
			return nil, mapErr(err)
		}
		result := make([]app.ActivityRow, len(rows))
		for i, row := range rows {
			result[i] = app.ActivityRow{RowID: row.RowID, ID: row.ID, Type: row.Type, ActorID: row.ActorID,
				SubjectID: row.SubjectID, ScopeID: row.ScopeID, Payload: row.Payload, CreatedAt: row.CreatedAt, Visible: row.Visible}
		}
		return result, nil
	})
}
