package app

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/audit"
)

var ErrFormTransferNotAllowed = errors.New("a space with a Form callout cannot be converted to a knowledge base")

type KnowledgeConversionPost struct {
	ID   uuid.UUID
	Kind string
}

func (s *SpaceWriteService) ConvertAgentKnowledge(ctx context.Context, agent uuid.UUID) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.SpaceWrites()
		if err := requirePlatformResourceOffer(ctx, tx); err != nil {
			return err
		}
		source, destination, err := repo.AgentKnowledgeConversion(ctx, agent)
		if err != nil {
			return err
		}
		posts, err := repo.KnowledgeConversionPosts(ctx, source)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(posts, func(post KnowledgeConversionPost) bool { return post.Kind == "form" }) {
			return ErrFormTransferNotAllowed
		}
		for _, post := range posts {
			if err := tx.Posts().Move(ctx, post.ID, destination, nil, nil, true); err != nil {
				return err
			}
			if _, err := MovePostDocumentFiles(ctx, tx, post.ID); err != nil {
				return err
			}
		}
		if err := repo.SelectOwnedAgentKnowledge(ctx, agent, source, destination); err != nil {
			return err
		}
		if err := tx.Stages().Touch(ctx, source); err != nil {
			return err
		}
		return recordResourceMove(ctx, tx, agent)
	})
}

func recordResourceMove(ctx context.Context, tx Transaction, id uuid.UUID) error {
	return tx.Audit().Append(ctx, &audit.Write{
		Category: "platform_resource", Action: "resource_moved", SubjectID: &id,
		InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted,
	})
}

type AgentKnowledge struct {
	Kind               string
	Space              uuid.UUID
	ReferencePrivilege string
	ContentsVisible    *bool
}

func (s *BootService) ContributorKnowledgeContentsVisible(ctx context.Context, contributor *NodeHeader) (*bool, error) {
	if contributor == nil || contributor.Type != "virtual_contributor" || !contributor.CanReadField("knowledgeContentsVisible") {
		return nil, nil
	}
	knowledge, err := s.Repository.ReadAgentKnowledge(ctx, contributor.ID)
	return knowledge.ContentsVisible, err
}

func (s *BootService) readAgentDetails(ctx context.Context, agent *NodeHeader, headers BootDocument, selection SpaceSelection) error {
	if agent == nil || agent.Type != "virtual_contributor" {
		return nil
	}
	if err := s.readContributorProfile(ctx, agent, selection.ActorFields); err != nil {
		return err
	}
	kind := slices.Contains(selection.ActorFields, "knowledgeKind") && agent.CanReadField("knowledgeKind")
	space := slices.Contains(selection.ActorFields, "knowledge") && agent.CanReadField("knowledge")
	if !kind && !space {
		return nil
	}
	source, err := s.Repository.ReadAgentKnowledge(ctx, agent.ID)
	if err != nil {
		return err
	}
	projection := agent.agentProjection()
	if kind {
		projection.KnowledgeKind = &source.Kind
	}
	if !space || source.Space == uuid.Nil {
		return nil
	}
	query := SubtreeQuery{Root: source.Space, IncludeRoot: true, Selection: selection}
	page, err := s.Reader.page(ctx, query, 1, subtreeScope(ctx, query), nil, nil)
	if err == nil && page != nil {
		if page.Headers[source.Space].Has(source.ReferencePrivilege) {
			delete(page.Headers, agent.ID)
			maps.Copy(headers, page.Headers)
			projection.Knowledge = &source.Space
		}
	}
	return err
}
