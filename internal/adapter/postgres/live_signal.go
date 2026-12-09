package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) SetLive(live app.LiveEvents) { s.live = live }

// SignalAfterCommit tells the keys' followers once the transaction commits; a store without a broker has none. A
// creation's keys are its ancestors nearest first, each told its depth.
func (s *BoundStore) SignalAfterCommit(topic string, keys []uuid.UUID, created *app.LiveCreation) {
	if s.live == nil {
		return
	}
	s.db.AfterCommit(func(context.Context) {
		for depth, key := range keys {
			var body json.RawMessage
			if created != nil {
				created.Depth = depth + 1
				body, _ = json.Marshal(created)
			}
			s.live.Signal(topic, key, body)
		}
	})
}
