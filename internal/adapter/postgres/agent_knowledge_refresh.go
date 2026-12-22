package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReadAgentKnowledgeRefresh(ctx context.Context, id uuid.UUID) (app.AgentKnowledgeRefresh, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.AgentKnowledgeRefresh, error) {
		row, err := bound.q.ReadAgentKnowledgeRefresh(ctx, id)
		return app.AgentKnowledgeRefresh{LastCompletedAt: row.LastCompletedAt, InProgress: row.InProgress}, mapErr(err)
	})
}
