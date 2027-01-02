package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/alkem-io/server-go/internal/domain"
)

func postBlueprintRoot(raw json.RawMessage) (map[string]json.RawMessage, []map[string]json.RawMessage, int, error) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || envelope == nil {
		return nil, nil, 0, domain.ErrInvalid
	}
	nodes, root, err := templateOverlayTree(envelope)
	if err != nil {
		return nil, nil, 0, invalidCarrier("blueprint.nodes", err)
	}
	if root == nil {
		return nil, nil, 0, domain.ErrInvalid
	}
	var nodeType string
	if json.Unmarshal(root.value["type"], &nodeType) != nil || nodeType != "post" {
		return nil, nil, 0, domain.ErrInvalid
	}
	return envelope, nodes, root.index, nil
}

func overlayPostTemplate(body, input json.RawMessage) (json.RawMessage, error) {
	var source, supplied map[string]json.RawMessage
	if json.Unmarshal(body, &source) != nil || source == nil || json.Unmarshal(input, &supplied) != nil || supplied == nil {
		return nil, domain.ErrInvalid
	}
	parsed, err := validateTemplateOverlayNodes(source, supplied)
	if err != nil {
		return nil, err
	}
	var data creationPostData
	var nodeType string
	if json.Unmarshal(parsed.source["type"], &nodeType) != nil || nodeType != "post" ||
		json.Unmarshal(parsed.source["data"], &data) != nil || data.Kind == "" {
		return nil, domain.ErrInvalid
	}
	if err := validatePostTemplateOverrides(source, supplied); err != nil {
		return nil, err
	}
	if profile := parsed.supplied["profile"]; profile != nil {
		parsed.source["profile"], err = overlayTemplateRootProfile(parsed.source["profile"], profile)
		if err != nil {
			return nil, err
		}
	}
	output := make(map[string]any, len(source))
	for key, value := range source {
		output[key] = value
	}
	output["nodes"] = parsed.nodes
	return json.Marshal(output)
}

func validatePostTemplateOverrides(source, supplied map[string]json.RawMessage) error {
	for key, value := range supplied {
		if key == "nodes" || key == "root" {
			continue
		}
		if key == "bindings" {
			if err := validateTemplateOverlayObject("blueprint.bindings", source[key], value); err != nil {
				return err
			}
		} else if err := validateTemplateOverlayField("blueprint."+key, source[key], value); err != nil {
			return err
		}
	}
	return nil
}

func templatePostInput(ctx context.Context, tx Transaction, input *CreatePostInput) (*PostTemplateSource, error) {
	if input.Template == nil {
		return nil, nil
	}
	state, err := readTemplateUseState(ctx, tx.TemplateUse(), VerdictActor(ctx), *input.Template, "post")
	if err != nil {
		return nil, err
	}
	source, err := tx.PostCreation().TemplateBody(ctx, input.Template, nil, true)
	if err != nil {
		return nil, err
	}
	source.CapturedAt = state.CapturedAt
	input.Blueprint, err = overlayPostTemplate(source.Body, input.Blueprint)
	if err != nil {
		return nil, err
	}
	return &source, nil
}

func overlayPostDefinition(source, supplied json.RawMessage) (json.RawMessage, error) {
	var definition creationPostData
	var patch map[string]json.RawMessage
	data, err := DecodeJSONObject(source, &definition)
	if errors.Join(err, json.Unmarshal(supplied, &patch)) != nil {
		return nil, domain.ErrInvalid
	}
	selected, err := decodeResponseTypeSelection(patch["allowed_response_types"])
	if err != nil {
		return nil, err
	}
	if selected != nil {
		if err := overlayPostResponses(definition, data, patch, selected); err != nil {
			return nil, err
		}
	}
	if raw := patch["settings"]; definition.Kind == "task_board" && raw != nil && string(raw) != "null" {
		var settings map[string]any
		if json.Unmarshal(raw, &settings) != nil {
			return nil, domain.ErrInvalid
		}
		merged, err := mergePostSetting(definition.Settings, settings)
		if err != nil {
			return nil, err
		}
		data["settings"], err = json.Marshal(merged)
		if err != nil {
			return nil, err
		}
		delete(patch, "settings")
	}
	for key, value := range patch {
		if err := validateTemplateOverlayField("blueprint.nodes/data/"+key, data[key], value); err != nil {
			return nil, err
		}
	}
	return json.Marshal(data)
}

func overlayPostResponses(definition creationPostData, data, patch map[string]json.RawMessage, selected []string) error {
	framing := cmp.Or(definition.BoardFraming, definition.Kind)
	originalPolicy, err := decodePostResponseDefinition(framing, definition.ResponsePolicy)
	if err != nil {
		return err
	}
	original, err := normalizePostResponseTypes(definition.Kind, definition.AllowedResponseTypes, definition.ResponseKind, originalPolicy.documents)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(selected, func(t string) bool { return !slices.Contains(original, t) }) {
		return errPostResponseKind
	}
	data["allowed_response_types"], data["response_kind"] = patch["allowed_response_types"], patch["response_kind"]
	delete(patch, "allowed_response_types")
	delete(patch, "response_kind")
	data["response_policy"], err = originalPolicy.overlayPolicy(selected, definition.ResponsePolicy)
	if err != nil {
		return err
	}
	if raw := patch["response_policy"]; len(raw) != 0 {
		policy, err := decodePostResponseDefinition(framing, raw)
		if err != nil {
			return err
		}
		if _, err := normalizePostResponseTypes(definition.Kind, selected, nil, policy.documents); err != nil {
			return err
		}
		patch["response_policy"], err = policy.overlayPolicy(selected, raw)
		if err != nil {
			return err
		}
	}
	return nil
}

func (d *postResponseDefinition) overlayPolicy(allowed []string, original json.RawMessage) (json.RawMessage, error) {
	if len(d.documents) == 0 {
		return original, nil
	}
	d.narrow(allowed)
	return json.Marshal(d.base)
}
