package resolver

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) CreateAgent(ctx context.Context, account uuid.UUID, blueprint any, handle *string) (*model.BlueprintResult, error) {
	encoded, _ := json.Marshal(blueprint)
	result, err := r.Svc.SpaceCreate.CreateContributorIntent(ctx, account, encoded, handle)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}

func (r *mutationResolver) UpdateAgent(ctx context.Context, id uuid.UUID, config any, knowledge *uuid.UUID, listed *bool, visibility *model.SearchVisibility, knowledgeContentsVisible *bool) (*model.Agent, error) {
	input := app.AgentWrite{ID: id, Knowledge: knowledge, Listed: listed, KnowledgeContentsVisible: knowledgeContentsVisible}
	if config != nil {
		input.Config, _ = json.Marshal(config)
	}
	if visibility != nil {
		for scope, value := range discoveryVisibility {
			if value == *visibility {
				input.Discovery = &scope
				break
			}
		}
	}
	if err := r.Svc.SpaceCreate.UpdateContributor(ctx, input); err != nil {
		return nil, err
	}
	return reread(ctx, r.Svc, id, func(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (*model.Agent, error) {
		agent, ok := bootActor(n, headers).(*model.Agent)
		if !ok {
			return nil, domain.ErrNotFound
		}
		return agent, nil
	})
}

func (r *agentResolver) Config(ctx context.Context, obj *model.Agent) (any, error) {
	return r.Svc.Boot.ContributorConfig(ctx, obj.Header)
}

func (r *agentResolver) KnowledgeContentsVisible(ctx context.Context, obj *model.Agent) (*bool, error) {
	return r.Svc.Boot.ContributorKnowledgeContentsVisible(ctx, obj.Header)
}

func (r *mutationResolver) RefreshAgentKnowledge(ctx context.Context, id uuid.UUID) (*model.Agent, error) {
	if err := r.Svc.SpaceCreate.UpdateContributor(ctx, app.AgentWrite{ID: id, RefreshKnowledge: true}); err != nil {
		return nil, err
	}
	return reread(ctx, r.Svc, id, func(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (*model.Agent, error) {
		agent, ok := bootActor(n, headers).(*model.Agent)
		if !ok {
			return nil, domain.ErrNotFound
		}
		return agent, nil
	})
}

func (r *queryResolver) AgentKnowledgeRefresh(ctx context.Context, id uuid.UUID) (*model.AgentKnowledgeRefreshResult, error) {
	status, err := r.Svc.Boot.AgentKnowledgeRefresh(ctx, id)
	if err != nil {
		return nil, err
	}
	return &model.AgentKnowledgeRefreshResult{LastCompletedAt: status.LastCompletedAt, InProgress: status.InProgress}, nil
}
