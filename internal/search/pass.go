package search

import (
	"context"
	"slices"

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
	types := append(slices.Clone(s.deps.Declarations.Indexed), "template")
	for after := uuid.Nil; ; {
		ids, err := s.deps.Store.SearchEntityIDsAfter(ctx, types, after, passBatch)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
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
	for after := uuid.Nil; ; {
		ids, err := s.deps.Store.SearchMessageIDsAfter(ctx, after, passBatch)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		actions, err := s.messageActions(ctx, ids)
		if err != nil {
			return err
		}
		live := slices.DeleteFunc(actions, func(action searchadapter.Action) bool { return action.Document == nil })
		if err := s.writeActions(ctx, live); err != nil {
			return err
		}
		after = ids[len(ids)-1]
	}
	if err := s.sweepIndex(ctx); err != nil {
		return err
	}
	return s.deps.Index.Publish(ctx)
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
		var unknown []uuid.UUID
		for _, id := range ids {
			if !keep[id] {
				unknown = append(unknown, id)
			}
		}
		var gone []searchadapter.Action
		if len(unknown) != 0 {
			messages, err := s.messageActions(ctx, unknown)
			if err != nil {
				return err
			}
			for _, action := range messages {
				if action.Document == nil {
					gone = append(gone, action)
				}
			}
		}
		if err := s.writeActions(ctx, gone); err != nil {
			return err
		}
		after = &ids[len(ids)-1]
	}
}
