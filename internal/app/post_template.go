package app

import (
	"context"
	"encoding/json"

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
	parsed.source["profile"], err = overlayTemplateRootProfile(parsed.source["profile"], parsed.supplied["profile"])
	if err != nil {
		return nil, err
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
