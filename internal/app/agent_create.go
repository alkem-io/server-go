package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type contributorInitialiser struct {
	Engine    string                     `json:"engine"`
	Source    string                     `json:"knowledge_source"`
	Knowledge *uuid.UUID                 `json:"knowledge"`
	Config    json.RawMessage            `json:"config"`
	Posts     []json.RawMessage          `json:"posts"`
	Links     *contributorLinkCollection `json:"link_collection"`
}

type contributorLinkCollection struct {
	Title string                        `json:"title"`
	Links []struct{ Title, URI string } `json:"links"`
}

func (s Creation) CreateContributorIntent(ctx context.Context, account uuid.UUID, raw json.RawMessage, handle *string) (*CopyResult, error) {
	var blueprint profileBlueprint[contributorInitialiser]
	if err := blueprint.decode(raw, "virtual_contributor"); err != nil {
		return nil, err
	}
	id, persona, kb := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	node := NewEntity{id, account, VerdictActor(ctx), "virtual_contributor", handle, blueprint.profile()}
	if err := validCreation(account, node.Author, node.Profile); err != nil {
		return nil, err
	}
	omissions, err := blueprint.omissions()
	if err != nil {
		return nil, err
	}
	input := blueprint.Nodes[0].Data
	if (len(input.Posts) > 0 || input.Links != nil) && input.Source != "owned" {
		return nil, domain.ErrInvalid
	}
	err = s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		if _, err := admitCatalogueCreation(ctx, tx, node); err != nil {
			return err
		}
		if err := createContributorSource(ctx, tx, node.ID, input); err != nil {
			return err
		}
		assets, err := blueprint.bindAssets(ctx, tx, &node.Profile)
		if err != nil {
			return err
		}
		if err := tx.Contributor(ctx, node, persona, kb, NewContributor{Engine: input.Engine, KnowledgeKind: input.Source,
			KnowledgeEntity: input.Knowledge, KnowledgeName: node.Profile.Name, PersonaConfig: json.RawMessage(`{}`)}); err != nil {
			return err
		}
		if len(input.Config) > 0 {
			if err := s.writeContributor(ctx, tx, AgentWrite{ID: id, Config: input.Config}); err != nil {
				return err
			}
		}
		if err := s.createContributorKnowledge(ctx, tx, kb, input.Posts, input.Links); err != nil {
			return err
		}
		return blueprint.persistProfile(ctx, tx, id, assets)
	})
	if err != nil {
		return nil, err
	}
	return &CopyResult{Root: id, Omissions: omissions}, nil
}

func createContributorSource(ctx context.Context, tx CreationTx, id uuid.UUID, input contributorInitialiser) error {
	enabled, err := tx.AgentEngineEnabled(ctx, input.Engine)
	if err != nil {
		return err
	}
	if !enabled {
		return domain.ErrUnavailable
	}
	switch input.Source {
	case "space":
		if input.Knowledge == nil {
			return domain.ErrInvalid
		}
		return contributorKnowledge(ctx, tx, id, *input.Knowledge)
	case "owned", "external", "none":
		if input.Knowledge != nil {
			return domain.ErrInvalid
		}
		return nil
	default:
		return domain.ErrInvalid
	}
}

func (s Creation) createContributorKnowledge(ctx context.Context, tx CreationTx, kb uuid.UUID, posts []json.RawMessage, collection *contributorLinkCollection) error {
	for _, post := range posts {
		if _, err := createPostInTx(ctx, tx, CreatePostInput{Parent: kb, Blueprint: post, Publish: new(true)}, nil, nil, s.Documents); err != nil {
			return fmt.Errorf("initial contributor post: %w", err)
		}
	}
	if collection == nil {
		return nil
	}
	role, err := tx.PostCreation().LinkRole(ctx, "item")
	if err != nil {
		return err
	}
	create := func(ctx context.Context, parent uuid.UUID, title string, data map[string]any, links ...map[string]any) (*CopyResult, error) {
		data["settings"], data["comments_enabled"] = map[string]any{}, false
		root := map[string]any{"key": "post", "type": "post", "parent": nil, "attributes": []any{},
			"profile": map[string]any{"display_name": title}, "data": data}
		objects := map[string]json.RawMessage{}
		blueprint, err := postBlueprintEnvelope("post", []any{root}, objects, objects, objects, links...)
		if err != nil {
			return nil, err
		}
		return createPostInTx(ctx, tx, CreatePostInput{Parent: parent, Blueprint: blueprint, Publish: new(true)}, nil, nil, s.Documents)
	}
	parent, err := create(ctx, kb, collection.Title, map[string]any{"content_kind": "text", "response_kind": "link",
		"response_policy": map[string]any{"who": "members", "accept_new": true}})
	if err != nil {
		return fmt.Errorf("initial contributor link collection: %w", err)
	}
	for _, link := range collection.Links {
		if _, err := create(ctx, parent.Root, link.Title, map[string]any{"content_kind": "link", "response_policy": map[string]any{}},
			map[string]any{"owner": "post", "role": role, "uri": link.URI, "title": link.Title}); err != nil {
			return fmt.Errorf("initial contributor link: %w", err)
		}
	}
	return nil
}
