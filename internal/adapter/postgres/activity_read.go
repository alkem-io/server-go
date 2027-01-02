package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// ActivityPage reads the feed in app.CollectPage rounds: each round reads a span of candidates after the scan position it
// keeps, which moves past every candidate read, and only the visible ones leave it. It returns the first rows, whether a
// visible row follows them and, when q.Total, the cursor-free count of the readable filtered rows, read by the first round.
func (s *Store) ActivityPage(ctx context.Context, q app.ActivityQuery) ([]app.ActivityRow, bool, int, error) {
	total, hasNext := 0, false
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page []app.ActivityRow, err error) {
		params := sqlc.ReadActivityPageParams{
			Space: q.Space, RequireSpaceRead: q.SpaceRead, Roles: q.Roles, Mine: q.Mine, Types: q.Types, ExcludeTypes: q.ExcludeTypes,
			AfterCreated: q.AfterCreated, AfterRow: q.AfterRow, WithTotal: q.Total, WithMessageText: q.MessageText,
		}
		kept := 0
		page, hasNext, err = app.CollectPage(ctx, q.First, func(ctx context.Context, span int) (read app.RoundRead[app.ActivityRow], err error) {
			// message texts are read for the visible rows the page still serves, not for its next-page row
			params.PageLimit, params.Need = int32(span), int32(q.First+1-kept) // #nosec G115 -- a span is the page size plus one, doubled after each full round; need is at most the page size plus one.
			rows, err := bound.q.ReadActivityPage(ctx, params)
			if err != nil {
				return read, mapErr(err)
			}
			// the one row of an empty page has no key and carries the total
			read = app.SpanRead(rows, func(r sqlc.ReadActivityPageRow) bool { return r.Visible },
				func(r sqlc.ReadActivityPageRow) app.ActivityRow {
					return app.ActivityRow{RowID: *r.RowID, ID: *r.ID, Type: *r.Type, ActorID: *r.ActorID, SubjectID: *r.SubjectID,
						ScopeID: *r.ScopeID, Payload: r.Payload, CreatedAt: *r.CreatedAt,
						MessageText: cardText(r.HasMessageText, r.MessageText, r.MessageMediaType, r.MessageFilename)}
				},
				func(r sqlc.ReadActivityPageRow) {
					if params.WithTotal { // every row, and the one row of an empty page, carries the total
						total = int(r.Total)
					}
					params.AfterCreated, params.AfterRow = r.CreatedAt, r.RowID
				})
			kept += len(read.Rows)
			params.WithTotal = false // the total is cursor-free: the first round reads it
			return read, nil
		})
		return page, err
	})
	return rows, hasNext, total, err
}

// cardText is the text a card shows for its message. A Matrix attachment's body is its file name unless a separate
// filename is stored, so an attachment's body is a caption only when it is not empty and differs from that filename.
func cardText(has bool, body, mediaType, filename string) *string {
	if !has || mediaType != "" && (body == "" || filename == "" || body == filename) {
		return nil
	}
	return &body
}
