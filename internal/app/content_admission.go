package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	schemakind "github.com/santhosh-tekuri/jsonschema/v6/kind"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

type creationAttribute struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

type creationNode struct {
	Key        string              `json:"key"`
	Type       string              `json:"type"`
	Data       json.RawMessage     `json:"data"`
	Attributes []creationAttribute `json:"attributes"`
}

type creationEnvelope struct {
	Root       string              `json:"root"`
	Nodes      []creationNode      `json:"nodes"`
	ChoiceSets []creationChoiceSet `json:"choiceSets"`
}

type creationChoiceSet struct {
	Type     string          `json:"type"`
	Settings json.RawMessage `json:"settings"`
	Values   []struct {
		Settings json.RawMessage `json:"settings"`
	} `json:"values"`
}

type creationPostData struct {
	Kind                 string          `json:"content_kind"`
	BoardFraming         string          `json:"board_framing"`
	AllowedResponseTypes []string        `json:"allowed_response_types"`
	ResponseKind         *string         `json:"response_kind"`
	Settings             json.RawMessage `json:"settings"`
	ResponseDefaults     json.RawMessage `json:"response_defaults"`
	ResponsePolicy       json.RawMessage `json:"response_policy"`
}

// ValidateBlueprintCarriers checks stored carrier shapes for every node, independently of the root type.
func ValidateBlueprintCarriers(ctx context.Context, tx Transaction, blueprint json.RawMessage) error {
	return validateBlueprintCarriers(ctx, tx.PostCreation().Schemas(), blueprint, false, false, nil)
}

func validateBlueprintCarriers(ctx context.Context, schemas *kind.Schemas, raw json.RawMessage, input, copied bool, rootPost *postResponseDefinition) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var envelope creationEnvelope
	if json.Unmarshal(raw, &envelope) != nil || envelope.Root == "" || len(envelope.Nodes) == 0 {
		return domain.ErrInvalid
	}
	validate := schemas.Validate
	if input {
		validate = schemas.ValidateInput
	}
	for _, node := range envelope.Nodes {
		if node.Type == "post" {
			policy, err := validateCreationPostData(schemas, node.Data, copied)
			if err != nil {
				return err
			}
			if rootPost != nil && node.Key == envelope.Root {
				*rootPost = policy
			}
		}
		for _, attribute := range node.Attributes {
			ns, name, ok := strings.Cut(attribute.Type, ".")
			if !ok {
				return domain.ErrInvalid
			}
			if err := validate(ns, name, attribute.Value); err != nil {
				return invalidCarrier("attribute value", err)
			}
		}
	}
	return validateCreationChoiceSets(schemas, envelope.ChoiceSets)
}

func validateCreationPostData(schemas *kind.Schemas, raw json.RawMessage, copied bool) (postResponseDefinition, error) {
	var data creationPostData
	if json.Unmarshal(raw, &data) != nil {
		return postResponseDefinition{}, domain.ErrInvalid
	}
	if len(data.Settings) == 0 {
		data.Settings = json.RawMessage("{}")
	}
	if err := schemas.Validate("post_kind", cmp.Or(data.BoardFraming, data.Kind), data.Settings); err != nil {
		return postResponseDefinition{}, invalidCarrier("post settings", err)
	}
	if len(data.ResponseDefaults) > 0 && string(data.ResponseDefaults) != "null" {
		defaults := data.ResponseDefaults
		var form map[string]json.RawMessage
		if copied && cmp.Or(data.BoardFraming, data.Kind) == "form" && json.Unmarshal(defaults, &form) == nil {
			// A copy keeps the stored form title and description as written; their length caps apply when they are written.
			delete(form, "title")
			delete(form, "description")
			defaults, _ = json.Marshal(form)
		}
		if err := kind.ValidatePostResponseDefaults(schemas, cmp.Or(data.BoardFraming, data.Kind), defaults); err != nil {
			return postResponseDefinition{}, invalidResponseDefaults(err)
		}
	}
	framing := cmp.Or(data.BoardFraming, data.Kind)
	policy, err := decodePostResponseDefinition(framing, data.ResponsePolicy)
	if err != nil {
		return policy, err
	}
	err = policy.normalize(schemas, data.Kind, framing, data.AllowedResponseTypes, data.ResponseKind)
	return policy, err
}

func validateCreationChoiceSets(schemas *kind.Schemas, choiceSets []creationChoiceSet) error {
	for _, choiceSet := range choiceSets {
		if choiceSet.Type == "core.poll_option" && len(choiceSet.Values) < kind.PollMinOptions {
			return domain.ErrInvalid
		}
		ns, name, ok := strings.Cut(choiceSet.Type, ".")
		if !ok {
			return domain.ErrInvalid
		}
		if len(choiceSet.Settings) > 0 {
			if err := schemas.Validate("attribute_type_settings", ns+"/"+name, choiceSet.Settings); err != nil {
				return invalidCarrier("choice set settings", err)
			}
		}
		for _, value := range choiceSet.Values {
			if len(value.Settings) > 0 {
				if err := schemas.Validate(ns, name, value.Settings); err != nil {
					return invalidCarrier("value settings", err)
				}
			}
		}
	}
	return nil
}

func invalidCarrier(name string, err error) error {
	return logging.Diagnostic(name).Annotate(fmt.Errorf("%s: %w: %w", name, domain.ErrInvalid, err))
}

func invalidResponseDefaults(err error) error {
	if validation, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
		for _, cause := range validation.Causes {
			if limit, ok := cause.ErrorKind.(*schemakind.MaxLength); ok && len(cause.InstanceLocation) == 1 {
				return &ValidationError{Message: fmt.Sprintf("response defaults %s may have at most %d characters", cause.InstanceLocation[0], limit.Want), Cause: err}
			}
		}
	}
	return invalidCarrier("response defaults", err)
}

func postBlueprintFraming(data creationPostData, nodes []map[string]json.RawMessage, root int) (string, error) {
	if data.Kind != "task_board" {
		return "", domain.ErrInvalid
	}
	var documents int
	for i, node := range nodes {
		var nodeType string
		if i == root || json.Unmarshal(node["type"], &nodeType) != nil || nodeType != "document" {
			continue
		}
		role, err := postBlueprintDocumentRole(node, node["adopt"] != nil)
		if err != nil {
			return "", err
		}
		if strings.EqualFold(string(role), string(PostDocumentContent)) {
			documents++
		}
	}
	framing := data.BoardFraming
	if framing == "" {
		framing = "text"
		if documents == 1 {
			framing = "document"
		}
	}
	if !validBoardFraming(framing) || documents > 1 || documents == 1 && framing != "document" {
		return "", domain.ErrInvalid
	}
	return framing, nil
}

func validBoardFraming(framing string) bool {
	switch framing {
	case "text", "cta", "document", "gallery", "poll", "contributors", "spaces", "form":
		return true
	default:
		return false
	}
}
