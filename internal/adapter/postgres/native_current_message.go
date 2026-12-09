package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReadCurrentMessages(ctx context.Context, refs []app.NativeMessageRef) (map[app.NativeMessageRef]app.CurrentMessage, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	rooms, messages := make([]uuid.UUID, len(refs)), make([]uuid.UUID, len(refs))
	for i, ref := range refs {
		rooms[i], messages[i] = ref.RoomID, ref.MessageID
	}
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) (map[app.NativeMessageRef]app.CurrentMessage, error) {
		rows, err := b.q.NativeCurrentMessages(ctx, sqlc.NativeCurrentMessagesParams{RoomIds: rooms, MessageIds: messages})
		if err != nil {
			return nil, err
		}
		result := make(map[app.NativeMessageRef]app.CurrentMessage, len(rows))
		for _, row := range rows {
			result[app.NativeMessageRef{RoomID: row.RoomID, MessageID: row.MessageID}] =
				app.CurrentMessage{Payload: row.Payload, Redacted: row.Redacted}
		}
		return result, nil
	})
}
