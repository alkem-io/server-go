package postgres

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) SearchMessageIDsAfter(ctx context.Context, after uuid.UUID, page int32) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		return bound.q.NativeSearchMessageIDsAfter(ctx, sqlc.NativeSearchMessageIDsAfterParams{After: after, Page: page})
	})
}

func (s *Store) SearchMessages(ctx context.Context, ids []uuid.UUID) ([]app.SearchMessage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.SearchMessage, error) {
		rows, err := bound.q.NativeSearchProjectedMessages(ctx, ids)
		if err != nil {
			return nil, err
		}
		messages := make([]app.SearchMessage, len(rows))
		for i, row := range rows {
			messages[i] = app.SearchMessage{ID: row.ID, RoomID: row.RoomID, RevisionID: row.RevisionID, OriginServerTS: row.OriginServerTs, Body: row.Body}
		}
		return messages, nil
	})
}

func (s *Store) SearchMessageContexts(ctx context.Context, hits []app.SearchMessage, before, after int) (map[uuid.UUID]app.RoomContextPage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID]app.RoomContextPage, error) {
		params := sqlc.NativeSearchContextEdgesParams{BeforeCount: int64(before), AfterCount: int64(after)}
		roomSet, eventSet := map[uuid.UUID]struct{}{}, map[uuid.UUID]struct{}{}
		for _, hit := range hits {
			params.EventIds = append(params.EventIds, hit.ID)
			params.RoomIds = append(params.RoomIds, hit.RoomID)
			params.Positions = append(params.Positions, hit.OriginServerTS)
			roomSet[hit.RoomID] = struct{}{}
			eventSet[hit.ID], eventSet[hit.RevisionID] = struct{}{}, struct{}{}
		}
		neighbors := map[uuid.UUID][]uuid.UUID{}
		if before+after != 0 {
			rows, err := bound.q.NativeSearchContextEdges(ctx, params)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				neighbors[row.EventID] = append(neighbors[row.EventID], row.ID)
				eventSet[row.ID] = struct{}{}
			}
		}
		records, err := selectedConversationRecords(ctx, bound, slices.Collect(maps.Keys(roomSet)), slices.Collect(maps.Keys(eventSet)))
		if err != nil {
			return nil, err
		}
		pages := make(map[uuid.UUID]app.RoomContextPage, len(hits))
		for _, hit := range hits {
			original, present := records[hit.ID]
			if !present || original.Redacted {
				return nil, fmt.Errorf("matrix search event was not materialized")
			}
			events := []app.MessageRecord{original}
			for _, id := range neighbors[hit.ID] {
				if record, present := records[id]; present {
					events = append(events, record)
				}
			}
			page := conversationContextPage(hit.OriginServerTS, events)
			if hit.RevisionID != hit.ID {
				replacement, present := records[hit.RevisionID]
				if !present || replacement.Redacted {
					return nil, fmt.Errorf("matrix search replacement was not materialized")
				}
				page.Event.Replacement = &replacement
			}
			pages[hit.ID] = page
		}
		return pages, nil
	})
}
