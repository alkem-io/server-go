package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (s *Store) ReadAgentPersona(ctx context.Context, id uuid.UUID) (app.AgentPersona, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.AgentPersona, error) {
		return bound.ReadAgentPersona(ctx, id)
	})
}

func (s *BoundStore) ReadAgentPersona(ctx context.Context, id uuid.UUID) (app.AgentPersona, error) {
	row, err := s.q.ReadAgentPersona(ctx, id)
	return app.AgentPersona{ID: row.Persona, Kind: row.Kind, Config: row.Config, Policy: row.ConfigPolicy}, mapErr(err)
}

func (s *Store) ReadAgentProfile(ctx context.Context, id uuid.UUID, wantEngine, wantDescription, wantCard bool) (app.PublicAgent, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.PublicAgent, error) {
		row, err := bound.q.ReadAgentProfile(ctx, sqlc.ReadAgentProfileParams{ID: id, WantEngine: wantEngine || wantCard,
			WantDescription: wantDescription, WantCard: wantCard})
		if err != nil {
			return app.PublicAgent{}, mapErr(err)
		}
		return agentProfile(row, wantEngine, wantCard)
	})
}

func agentProfile(row sqlc.ReadAgentProfileRow, wantEngine, wantCard bool) (app.PublicAgent, error) {
	var profile app.PublicAgent
	if len(row.Description) != 0 {
		if err := json.Unmarshal(row.Description, &profile.KnowledgeDescription); err != nil {
			return profile, err
		}
	}
	var engineCard json.RawMessage
	if row.EngineName != "" {
		engine := struct {
			app.ConfigAIEngine
			DisplayName json.RawMessage `json:"displayName"`
		}{DisplayName: row.DisplayName}
		if len(row.EngineCard) != 0 {
			if err := json.Unmarshal(row.EngineCard, &engine.ConfigAIEngine); err != nil {
				return profile, err
			}
		}
		engine.Name, engine.Enabled, engine.Capabilities = row.EngineName, row.Enabled, row.Capabilities
		encoded, err := json.Marshal(engine)
		if err != nil {
			return profile, err
		}
		if wantEngine {
			profile.Engine = encoded
		}
		if len(row.EngineCard) != 0 {
			engineCard = encoded
		}
	}
	if wantCard {
		var card agentProfileCard
		if len(row.Card) != 0 {
			if err := json.Unmarshal(row.Card, &card); err != nil {
				return profile, err
			}
		}
		card.AIEngine = engineCard
		card.Attestation = nil
		if row.Attestation != uuid.Nil {
			card.Attestation = &agentCardAttestation{ID: row.Attestation, Kind: "trust.agent_model_card",
				Format: row.AttestationFormat, Status: row.AttestationStatus, Claims: row.Claims}
		}
		var err error
		profile.ModelCard, err = json.Marshal(card)
		return profile, err
	}
	return profile, nil
}

type agentProfileCard struct {
	SpaceUsage  json.RawMessage       `json:"spaceUsage"`
	Monitoring  json.RawMessage       `json:"monitoring"`
	AIEngine    json.RawMessage       `json:"aiEngine"`
	Attestation *agentCardAttestation `json:"attestation"`
}

type agentCardAttestation struct {
	ID     uuid.UUID       `json:"id"`
	Kind   string          `json:"kind"`
	Format string          `json:"format"`
	Status string          `json:"status"`
	Claims json.RawMessage `json:"claims"`
}

func (t *graphCreationTx) AgentSecretPaths(ctx context.Context, kind string) ([]app.AgentSecretPath, error) {
	rows, err := t.q.ReadAgentSecretPaths(ctx, kind)
	paths := make([]app.AgentSecretPath, len(rows))
	for i, row := range rows {
		paths[i] = app.AgentSecretPath{Input: row.InputPath, Reference: row.ReferencePath}
	}
	return paths, mapErr(err)
}

func (t *graphCreationTx) StorePersonaSecret(ctx context.Context, persona, id uuid.UUID, kind string, sealed []byte) error {
	n, err := t.q.StorePersonaSecret(ctx, sqlc.StorePersonaSecretParams{ID: id, Persona: persona, Kind: kind, Ciphertext: sealed})
	if err == nil && n != 1 {
		return domain.ErrInvalid
	}
	return mapErr(err)
}

func (t *graphCreationTx) AgentEngineEnabled(ctx context.Context, engine string) (bool, error) {
	enabled, err := t.q.ReadAgentEngineEnabled(ctx, engine)
	return enabled, mapErr(err)
}

func (t *graphCreationTx) UpdateContributor(ctx context.Context, update app.AgentWrite) error {
	params := sqlc.UpdateContributorParams{ID: update.ID, Listed: update.Listed, Knowledge: update.Knowledge,
		Config: update.Config, KnowledgeContentsVisible: update.KnowledgeContentsVisible}
	if update.Discovery != nil {
		params.Discovery = sqlc.NullDiscoveryScope{DiscoveryScope: sqlc.DiscoveryScope(*update.Discovery), Valid: true}
	}
	n, err := t.q.UpdateContributor(ctx, params)
	if err == nil && n == 0 {
		if update.KnowledgeContentsVisible != nil {
			return &app.ValidationError{Message: "the contributor must select its own knowledge base", Cause: domain.ErrInvalid}
		}
		return domain.ErrNotFound
	}
	switch {
	case update.Knowledge != nil:
		t.recordAccessChange(accessSubtree, entity.PlatformID)
	case update.KnowledgeContentsVisible != nil:
		t.recordAccessChange(accessSubtree, update.ID)
	}
	return mapErr(err)
}
