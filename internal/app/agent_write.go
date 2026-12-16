package app

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type AgentPersona struct {
	ID             uuid.UUID
	Kind           string
	Engine         string
	Knowledge      *uuid.UUID
	Config, Policy json.RawMessage
}

// EffectiveKnowledge keeps website-backed guidance independent of its stored selection.
func (persona AgentPersona) EffectiveKnowledge() *uuid.UUID {
	if persona.Engine == "guidance" {
		return nil
	}
	return persona.Knowledge
}

type AgentWrite struct {
	ID                       uuid.UUID
	RefreshKnowledge         bool
	Config                   json.RawMessage
	Knowledge                *uuid.UUID
	Listed                   *bool
	Discovery                *string
	KnowledgeContentsVisible *bool
}

type AgentSecretPath struct{ Input, Reference string }

type agentWriteRows interface {
	ReadAgentPersona(context.Context, uuid.UUID) (AgentPersona, error)
	AgentSecretPaths(context.Context, string) ([]AgentSecretPath, error)
	StorePersonaSecret(context.Context, uuid.UUID, uuid.UUID, string, []byte) error
	AgentEngineEnabled(context.Context, string) (bool, error)
	UpdateContributor(context.Context, AgentWrite) error
	QueueAgentKnowledge(context.Context, uuid.UUID, VCIngestionJob) error
	ReadKnowledgeAudienceVersion(context.Context, uuid.UUID) (string, error)
	LockKnowledgeAudienceVersion(context.Context, uuid.UUID) (string, error)
}

func (s Creation) UpdateContributor(ctx context.Context, input AgentWrite) error {
	if input.RefreshKnowledge {
		return s.refreshContributorKnowledge(ctx, input.ID)
	}
	return s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		if err := requireDemands(ctx, tx.PostCreation(), input.ID, "UPDATE"); err != nil {
			return err
		}
		if input.Knowledge != nil {
			if err := contributorKnowledge(ctx, tx, input.ID, *input.Knowledge); err != nil {
				return err
			}
		}
		return s.writeContributor(ctx, tx, input)
	})
}

func (s Creation) writeContributor(ctx context.Context, tx CreationTx, input AgentWrite) error {
	if len(input.Config) > 0 {
		persona, err := tx.ReadAgentPersona(ctx, input.ID)
		if err != nil {
			return err
		}
		input.Config, err = s.agentConfigPatch(ctx, tx, persona, input.Config)
		if err != nil {
			return err
		}
	}
	return tx.UpdateContributor(ctx, input)
}

func contributorKnowledge(ctx context.Context, tx CreationTx, agent, source uuid.UUID) error {
	if err := requireDemands(ctx, tx.PostCreation(), source); err != nil {
		return err
	}
	node, err := tx.Entities().FindByID(ctx, source)
	if err != nil {
		return err
	}
	if node.Type != entity.TypeSpace && (node.Type != entity.TypeKnowledgeBase || node.ParentID != agent) {
		return domain.ErrInvalid
	}
	return nil
}
