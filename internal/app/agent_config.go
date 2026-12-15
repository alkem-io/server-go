package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type agentConfigPolicy struct {
	Paths     []string
	Privilege string
	Schema    json.RawMessage `json:"value_schema"`
}

func (persona AgentPersona) configuration() (agentConfigPolicy, map[string]any, error) {
	var policy agentConfigPolicy
	var saved map[string]any
	if json.Unmarshal(persona.Policy, &policy) != nil || json.Unmarshal(persona.Config, &saved) != nil || saved == nil {
		return policy, nil, domain.ErrUnavailable
	}
	return policy, saved, nil
}

func (s Creation) agentConfigPatch(ctx context.Context, tx CreationTx, persona AgentPersona, raw json.RawMessage) (json.RawMessage, error) {
	policy, saved, err := persona.configuration()
	if err != nil {
		return nil, err
	}
	var patch map[string]any
	if json.Unmarshal(raw, &patch) != nil || patch == nil {
		return nil, domain.ErrInvalid
	}
	paths, err := tx.AgentSecretPaths(ctx, persona.Kind)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		input, key := configPointer(patch, path.Input, false)
		credential, supplied := input[key]
		delete(input, key)
		if !supplied {
			continue
		}
		plaintext, ok := credential.(string)
		if !ok || plaintext == "" {
			return nil, domain.ErrInvalid
		}
		if err := s.rotateAgentSecret(ctx, tx, persona.ID, saved, path.Reference, key, plaintext); err != nil {
			return nil, err
		}
	}
	schemas, err := kind.CompileSchemas(map[string][]byte{"agent/config": policy.Schema})
	if err != nil {
		return nil, domain.ErrUnavailable
	}
	if err := validateAgentConfig(schemas, patch); err != nil {
		return nil, err
	}
	mergeConfigObject(saved, patch)
	if _, supplied := patch["prompt_graph"]; supplied {
		if err := validateAgentConfig(schemas, map[string]any{"prompt_graph": saved["prompt_graph"]}); err != nil {
			return nil, err
		}
	}
	return json.Marshal(saved)
}

func validateAgentConfig(schemas *kind.Schemas, config map[string]any) error {
	public, err := json.Marshal(config)
	if err != nil || schemas.Validate("agent", "config", public) != nil {
		return domain.ErrInvalid
	}
	return nil
}

func (s Creation) rotateAgentSecret(ctx context.Context, tx CreationTx, persona uuid.UUID, config map[string]any, pointer, kind, value string) error {
	if s.SealSecret == nil {
		return domain.ErrUnavailable
	}
	container, key := configPointer(config, pointer, true)
	id := uuid.Must(uuid.NewV7())
	if stored, ok := container[key].(string); ok {
		var err error
		id, err = uuid.Parse(stored)
		if err != nil {
			return domain.ErrUnavailable
		}
	}
	plain := []byte(value)
	defer clear(plain)
	sealed, err := s.SealSecret(id, plain)
	if err != nil {
		return fmt.Errorf("load contributor credential keyring: %w: %w", domain.ErrUnavailable, err)
	}
	if err := tx.StorePersonaSecret(ctx, persona, id, kind, sealed); err != nil {
		return err
	}
	container[key] = id.String()
	return nil
}

func mergeConfigObject(target, patch map[string]any) {
	for key, value := range patch {
		current, currentObject := target[key].(map[string]any)
		change, changeObject := value.(map[string]any)
		_, nodesSupplied := change["nodes"]
		_, edgesSupplied := change["edges"]
		if key == "prompt_graph" && (typedPromptGraph(change) ||
			typedPromptGraph(current) && nodesSupplied && edgesSupplied) {
			target[key] = value
			continue
		}
		if currentObject && changeObject {
			mergeConfigObject(current, change)
		} else {
			target[key] = value
		}
	}
}

func typedPromptGraph(graph map[string]any) bool {
	nodes, _ := graph["nodes"].([]any)
	if len(nodes) == 0 {
		return false
	}
	node, _ := nodes[0].(map[string]any)
	_, typed := node["type"]
	return typed
}

func configPointer(root map[string]any, pointer string, create bool) (map[string]any, string) {
	segments := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	unescape := strings.NewReplacer("~1", "/", "~0", "~")
	for _, segment := range segments[:len(segments)-1] {
		key := unescape.Replace(segment)
		child, _ := root[key].(map[string]any)
		if child == nil && create {
			child = map[string]any{}
			root[key] = child
		}
		root = child
	}
	return root, unescape.Replace(segments[len(segments)-1])
}

func (s *BootService) ContributorConfig(ctx context.Context, n *NodeHeader) (any, error) {
	if !n.Has("READ") {
		return nil, nil
	}
	return readDocument(ctx, s.Repository, func(ctx context.Context) (any, error) {
		return s.contributorConfig(ctx, n.ID)
	})
}

func (s *BootService) contributorConfig(ctx context.Context, id uuid.UUID) (any, error) {
	persona, err := s.Repository.ReadAgentPersona(ctx, id)
	if err != nil {
		return nil, err
	}
	policy, stored, err := persona.configuration()
	if err != nil || policy.Privilege == "" {
		return nil, domain.ErrUnavailable
	}
	allowed, err := s.Repository.Credentials().HasPrivilege(ctx, VerdictActor(ctx), id, policy.Privilege)
	if err != nil || !allowed {
		return nil, err
	}
	filtered := map[string]any{}
	for _, pointer := range policy.Paths {
		container, key := configPointer(stored, pointer, false)
		if value, ok := container[key]; ok {
			output, name := configPointer(filtered, pointer, true)
			output[name] = value
		}
	}
	return filtered, nil
}
