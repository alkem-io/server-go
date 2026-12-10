package search

import (
	"context"

	"github.com/google/uuid"

	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
)

// messageActions updates the original event key or removes it when there is no
// longer searchable text.
func (s *Service) messageActions(ctx context.Context, ids []uuid.UUID) ([]searchadapter.Action, error) {
	messages, err := s.deps.Store.SearchMessages(ctx, ids)
	if err != nil {
		return nil, err
	}
	docs := make(map[uuid.UUID]*searchadapter.Document, len(messages))
	for _, message := range messages {
		content := text(&message.Body)
		if content == "" {
			continue
		}
		docs[message.ID] = &searchadapter.Document{
			ID: message.ID, EntityType: "message", Kind: "text", Content: content,
			Ancestors: []uuid.UUID{message.RoomID}, MessageTS: message.OriginServerTS, Revision: &message.RevisionID,
		}
	}
	actions := make([]searchadapter.Action, len(ids))
	for i, id := range ids {
		actions[i] = searchadapter.Action{ID: id, Document: docs[id]}
	}
	return actions, nil
}
