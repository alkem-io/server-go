package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) DeletePreflightRows(ctx context.Context, node uuid.UUID, sampleLimit int32) (app.DeleteBlockerRows, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.DeleteBlockerRows, error) {
		return bound.readDeleteBlockers(ctx, sqlc.DeletePreflightRowsParams{Node: node, SampleLimit: sampleLimit})
	})
}

func (s *BoundStore) readDeleteBlockers(ctx context.Context, params sqlc.DeletePreflightRowsParams) (app.DeleteBlockerRows, error) {
	rows, err := s.q.DeletePreflightRows(ctx, params)
	if err != nil || len(rows) == 0 {
		return app.DeleteBlockerRows{}, mapErr(err)
	}
	result := app.DeleteBlockerRows{Readable: rows[0].Readable, Admitted: rows[0].Admitted, Operable: rows[0].Operable,
		SubscriptionLinked: rows[0].SubscriptionLinked, Parent: rows[0].ParentID}
	for _, row := range rows {
		if row.Kind == nil {
			continue
		}
		if n := len(result.Groups); n == 0 || result.Groups[n-1].Kind != *row.Kind || result.Groups[n-1].ResourceKind != string(row.ResourceKind.AuthzEntityType) {
			result.Groups = append(result.Groups, app.DeleteBlockerGroup{Kind: *row.Kind, ResourceKind: string(row.ResourceKind.AuthzEntityType),
				Total: int(*row.Total), Unresolvable: int(*row.Unresolvable)})
		}
		if row.Sample != nil {
			if params.SpaceRetirement {
				result.KnowledgeUsers = append(result.KnowledgeUsers, *row.Sample)
			} else {
				g := &result.Groups[len(result.Groups)-1]
				g.Samples = append(g.Samples, app.DeleteBlockerSample{ID: *row.Sample, Deletable: *row.Deletable, Actor: *row.Actor})
			}
		}
	}
	return result, nil
}
