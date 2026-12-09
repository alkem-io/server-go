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

func (s *Store) ReadLibraryCatalogue(ctx context.Context, query app.LibraryCatalogueQuery) (int, []app.LibraryItem, error) {
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.ReadLibraryCatalogueRow, error) {
		return bound.q.ReadLibraryCatalogue(ctx, sqlc.ReadLibraryCatalogueParams{Admin: query.Admin, EntityType: sqlc.AuthzEntityType(query.EntityType),
			Account: query.Account, Terms: query.Terms, AfterUnpromoted: query.AfterUnpromoted, AfterAt: query.AfterAt, AfterID: query.AfterID, Page: query.Page})
	})
	if err == nil && !row.Admitted { // the admin list without the type's declared list privilege: no rows, no count
		return 0, nil, domain.ErrForbidden
	}
	items := make([]app.LibraryItem, len(row.Ids)) // none on an error
	for i, id := range row.Ids {
		items[i] = app.LibraryItem{ID: id, CreatedAt: row.Created[i], Unpromoted: row.Unpromoted[i]}
	}
	return int(row.Total), items, mapErr(err)
}

func (s *Store) ReadCatalogueFaces(ctx context.Context, ids []uuid.UUID, count, pair bool) (map[uuid.UUID]app.CatalogueFace, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ReadCatalogueFacesRow, error) {
		return bound.q.ReadCatalogueFaces(ctx, sqlc.ReadCatalogueFacesParams{Ids: ids, Count: count, Pair: pair})
	})
	faces := make(map[uuid.UUID]app.CatalogueFace, len(rows))
	for _, row := range rows {
		face := app.CatalogueFace{Host: row.Host, Templates: int(row.Templates), Listed: row.Listed, Subdomain: row.Subdomain}
		if row.DiscoveryScope.Valid {
			scope := string(row.DiscoveryScope.DiscoveryScope)
			face.DiscoveryScope = &scope
		}
		faces[row.ID] = face
	}
	return faces, mapErr(err)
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
