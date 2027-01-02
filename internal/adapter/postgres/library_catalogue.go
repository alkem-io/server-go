package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// ReadLibraryCatalogue reads a library page in rounds after the cursor (app.CollectPage, #237): only the listed rows leave a
// round, and the scan position stays in it. The total is its own statement, read only when selected.
func (s *Store) ReadLibraryCatalogue(ctx context.Context, query app.LibraryCatalogueQuery) (int, []app.LibraryItem, bool, error) {
	type page struct {
		total   int
		items   []app.LibraryItem
		hasNext bool
	}
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page, error) {
		params := sqlc.ReadLibraryCatalogueParams{Admin: query.Admin, EntityType: sqlc.AuthzEntityType(query.EntityType), Account: query.Account,
			Terms: query.Terms, AfterUnpromoted: query.AfterUnpromoted, AfterAt: query.AfterAt, AfterID: query.AfterID}
		var listed page
		var err error
		listed.items, listed.hasNext, err = app.CollectPage(ctx, int(query.Page), func(ctx context.Context, span int) (app.RoundRead[app.LibraryItem], error) {
			params.Span = int32(min(span, math.MaxInt32)) // #nosec G115 -- clamped to int32 above.
			row, err := bound.q.ReadLibraryCatalogue(ctx, params)
			if err != nil {
				return app.RoundRead[app.LibraryItem]{}, err
			}
			if !row.Admitted { // the admin list without the type's declared list privilege: no rows, no count
				return app.RoundRead[app.LibraryItem]{}, domain.ErrForbidden
			}
			read := app.RoundRead[app.LibraryItem]{Read: len(row.Ids)}
			for i, id := range row.Ids {
				if row.Listed[i] {
					read.Rows = append(read.Rows, app.LibraryItem{ID: id, CreatedAt: row.Created[i], Unpromoted: row.Unpromoted[i]})
				}
			}
			if n := read.Read; n > 0 {
				params.AfterUnpromoted, params.AfterAt, params.AfterID = &row.Unpromoted[n-1], &row.Created[n-1], &row.Ids[n-1]
			}
			return read, nil
		})
		if err != nil {
			return page{}, err
		}
		if query.Total {
			total, err := bound.q.ReadLibraryCatalogueTotal(ctx, sqlc.ReadLibraryCatalogueTotalParams{Admin: query.Admin,
				EntityType: sqlc.AuthzEntityType(query.EntityType), Account: query.Account, Terms: query.Terms})
			listed.total = int(total)
			return listed, err
		}
		return listed, nil
	})
	return result.total, result.items, result.hasNext, mapErr(err)
}

func (s *Store) ReadHubDetails(ctx context.Context, selected, curated []uuid.UUID, verifyRead bool) ([]app.HubDetail, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ReadHubDetailsRow, error) {
		return bound.q.ReadHubDetails(ctx, sqlc.ReadHubDetailsParams{Selection: selected, Curated: curated, VerifyRead: verifyRead})
	})
	if err != nil {
		return nil, mapErr(err)
	}
	details := make([]app.HubDetail, len(rows))
	for i, row := range rows {
		detail := app.HubDetail{Owner: row.Owner, Target: row.Target, SortOrder: int(row.SortOrder), Role: row.Role, Actor: row.IsActor}
		if row.Selection != nil {
			if err := json.Unmarshal(row.Selection, &detail.Selection); err != nil {
				return nil, fmt.Errorf("hub selection: %w", err)
			}
		}
		details[i] = detail
	}
	return details, nil
}
