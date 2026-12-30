package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// ReadLibraryCatalogue reads a library page in rounds after the cursor, the first as long as the page and each next twice
// the last, after the last row read, until the page holds its rows or the list ends (#237). The total is its own
// statement, read only when selected.
func (s *Store) ReadLibraryCatalogue(ctx context.Context, query app.LibraryCatalogueQuery) (int, []app.LibraryItem, error) {
	type page struct {
		total int
		items []app.LibraryItem
	}
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page, error) {
		params := sqlc.ReadLibraryCatalogueParams{Admin: query.Admin, EntityType: sqlc.AuthzEntityType(query.EntityType), Account: query.Account,
			Terms: query.Terms, AfterUnpromoted: query.AfterUnpromoted, AfterAt: query.AfterAt, AfterID: query.AfterID, Span: query.Page}
		var listed page
		for {
			row, err := bound.q.ReadLibraryCatalogue(ctx, params)
			if err != nil {
				return page{}, err
			}
			if !row.Admitted { // the admin list without the type's declared list privilege: no rows, no count
				return page{}, domain.ErrForbidden
			}
			for i, id := range row.Ids {
				if row.Listed[i] && len(listed.items) < int(query.Page) {
					listed.items = append(listed.items, app.LibraryItem{ID: id, CreatedAt: row.Created[i], Unpromoted: row.Unpromoted[i]})
				}
			}
			n := len(row.Ids)
			if len(listed.items) == int(query.Page) || n < int(params.Span) {
				break
			}
			params.AfterUnpromoted, params.AfterAt, params.AfterID, params.Span = &row.Unpromoted[n-1], &row.Created[n-1], &row.Ids[n-1], params.Span*2
		}
		if query.Total {
			total, err := bound.q.ReadLibraryCatalogueTotal(ctx, sqlc.ReadLibraryCatalogueTotalParams{Admin: query.Admin,
				EntityType: sqlc.AuthzEntityType(query.EntityType), Account: query.Account, Terms: query.Terms})
			listed.total = int(total)
			return listed, err
		}
		return listed, nil
	})
	return result.total, result.items, mapErr(err)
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
