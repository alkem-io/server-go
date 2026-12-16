package app

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/credential"
)

type AgentKnowledgeRefresh struct {
	LastCompletedAt *time.Time
	InProgress      bool
}

func (s *BootService) AgentKnowledgeRefresh(ctx context.Context, id uuid.UUID) (AgentKnowledgeRefresh, error) {
	return readDocument(ctx, s.Repository, func(ctx context.Context) (AgentKnowledgeRefresh, error) {
		if _, err := checkVisibleAction(ctx, s.Guard, id, credential.PrivilegeUpdate()); err != nil {
			return AgentKnowledgeRefresh{}, err
		}
		return s.Repository.ReadAgentKnowledgeRefresh(ctx, id)
	})
}
