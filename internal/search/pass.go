package search

import (
	"context"

	"github.com/google/uuid"

	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const passBatch = 500
const scanPage = 1000

// Handle reconciles by current database state. Replay writes the same document IDs and deletes only confirmed absences.
func (s *Service) Handle(ctx context.Context, event app.OutboxMessage) error {
	if event.Kind != app.SearchReindexKind {
		return domain.ErrInvalid
	}
	if err := s.deps.Index.Ensure(ctx); err != nil {
		return err
	}
	for after := uuid.Nil; ; {
		ids, err := s.deps.Store.SearchEntityIDsAfter(ctx, s.deps.Declarations.Indexed, after, passBatch)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return s.sweepIndex(ctx)
		}
		actions, err := s.documents(ctx, ids)
		if err != nil {
			return err
		}
		if err := s.writeActions(ctx, actions); err != nil {
			return err
		}
		after = ids[len(ids)-1]
	}
}

func (s *Service) sweepIndex(ctx context.Context) error {
	for after := (*uuid.UUID)(nil); ; {
		ids, err := s.deps.Index.IDsAfter(ctx, after, scanPage)
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err := s.deps.Store.SearchEntities(ctx, ids)
		if err != nil {
			return err
		}
		keep := make(map[uuid.UUID]bool, len(rows))
		for _, row := range rows {
			keep[row.ID] = document(s.deps.Declarations, row) != nil
		}
		var gone []searchadapter.Action
		for _, id := range ids {
			if !keep[id] {
				gone = append(gone, searchadapter.Action{ID: id})
			}
		}
		if err := s.writeActions(ctx, gone); err != nil {
			return err
		}
		after = &ids[len(ids)-1]
	}
}
