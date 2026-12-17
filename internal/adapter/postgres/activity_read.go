package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// ActivityPage returns the page rows and, when q.Total, the cursor-free count of the readable filtered rows.
func (s *Store) ActivityPage(ctx context.Context, q app.ActivityQuery) ([]app.ActivityRow, int, error) {
	total := 0
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.ActivityRow, error) {
		rows, err := bound.q.ReadActivityPage(ctx, sqlc.ReadActivityPageParams{
			Space: q.Space, RequireSpaceRead: q.RequireSpaceRead, Roles: q.Roles, Mine: q.Mine, Types: q.Types, ExcludeTypes: q.ExcludeTypes,
			AfterCreated: q.AfterCreated, AfterRow: q.AfterRow, PageLimit: q.Limit, WithTotal: q.Total, WithMessageText: q.MessageText,
		})
		if err != nil {
			return nil, mapErr(err)
		}
		result := make([]app.ActivityRow, 0, len(rows))
		for _, row := range rows {
			total = int(row.Total)
			if row.RowID == nil { // the total row of an empty page
				continue
			}
			messageText := cardText(row.HasMessageText, row.MessageText, row.MessageMediaType, row.MessageFilename)
			result = append(result, app.ActivityRow{RowID: *row.RowID, ID: *row.ID, Type: *row.Type, ActorID: *row.ActorID,
				SubjectID: *row.SubjectID, ScopeID: *row.ScopeID, Payload: row.Payload, MessageText: messageText, CreatedAt: *row.CreatedAt, Visible: row.Visible})
		}
		return result, nil
	})
	return rows, total, err
}

// cardText is the text a card shows for its message. A Matrix attachment's body is its file name unless a separate
// filename is stored, so an attachment's body is a caption only when it is not empty and differs from that filename.
func cardText(has bool, body, mediaType, filename string) *string {
	if !has || mediaType != "" && (body == "" || filename == "" || body == filename) {
		return nil
	}
	return &body
}
