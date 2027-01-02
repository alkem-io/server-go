package kind

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Normalize materializes declared property defaults, then validates with the registry's compiled schema.
func (s *Schemas) Normalize(namespace, name string, raw []byte) (json.RawMessage, error) {
	key := namespace + "/" + name
	if s == nil || s.byRow[key] == nil {
		return nil, fmt.Errorf("no compiled value_schema for %s", key)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if err := s.NormalizeValue(namespace, name, value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// NormalizeValue applies the same defaults and validation to an already decoded JSON value.
func (s *Schemas) NormalizeValue(namespace, name string, value any) error {
	key := namespace + "/" + name
	if s == nil || s.byRow[key] == nil {
		return fmt.Errorf("no compiled value_schema for %s", key)
	}
	schema := s.byRow[key]
	s.applyDefaults(schema, value)
	return schema.Validate(value)
}

// Overrides projects an object onto the settings that differ from their declared defaults.
func (s *Schemas) Overrides(namespace, name string, raw []byte) (json.RawMessage, error) {
	key := namespace + "/" + name
	if s == nil || s.byRow[key] == nil {
		return nil, fmt.Errorf("no compiled value_schema for %s", key)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: settings must be an object", key)
	}
	s.removeDefaults(s.byRow[key], object)
	return json.Marshal(object)
}

func (s *Schemas) removeDefaults(schema *jsonschema.Schema, object map[string]any) {
	for name, property := range schema.Properties {
		value, present := object[name]
		if !present {
			continue
		}
		nested, isObject := value.(map[string]any)
		declared, hasDefault := s.defaults[property]
		if defaultObject, ok := declared.(map[string]any); ok && isObject {
			value, declared = copyJSONDefault(nested), copyJSONDefault(defaultObject)
			s.applyDefaults(property, value)
			s.applyDefaults(property, declared)
		}
		if hasDefault && reflect.DeepEqual(value, declared) {
			delete(object, name)
		} else if isObject {
			s.removeDefaults(property, nested)
		}
	}
}

func (s *Schemas) applyDefaults(schema *jsonschema.Schema, value any) {
	object, ok := value.(map[string]any)
	if !ok {
		return
	}
	for name, property := range schema.Properties {
		child, present := object[name]
		if declared, exists := s.defaults[property]; !present && exists {
			child = copyJSONDefault(declared)
			object[name] = child
		}
		s.applyDefaults(property, child)
	}
}

func copyJSONDefault(value any) any {
	switch value := value.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(value))
		for name, child := range value {
			cloned[name] = copyJSONDefault(child)
		}
		return cloned
	case []any:
		cloned := make([]any, len(value))
		for i, child := range value {
			cloned[i] = copyJSONDefault(child)
		}
		return cloned
	default:
		return value
	}
}

type defaultPosition struct {
	schema          *jsonschema.Schema
	plain, property bool
}

func (s *Schemas) collectDefaults(position defaultPosition, seen map[defaultPosition]bool) error {
	node := position.schema
	if node == nil || seen[position] {
		return nil
	}
	seen[position] = true
	if node.Default != nil {
		if !position.plain || !position.property {
			return fmt.Errorf("default outside plain properties at %s", node.Location)
		}
		if err := node.Validate(*node.Default); err != nil {
			return fmt.Errorf("invalid default at %s: %w", node.Location, err)
		}
		s.defaults[node] = *node.Default
	}
	for _, child := range node.Properties {
		if err := s.collectDefaults(defaultPosition{child, position.plain, true}, seen); err != nil {
			return err
		}
	}
	for _, child := range composedSchemas(node) {
		if err := s.collectDefaults(defaultPosition{schema: child}, seen); err != nil {
			return err
		}
	}
	return nil
}

func composedSchemas(s *jsonschema.Schema) []*jsonschema.Schema {
	out := []*jsonschema.Schema{s.Ref, s.RecursiveRef, s.Not, s.If, s.Then, s.Else, s.PropertyNames,
		s.Contains, s.UnevaluatedProperties, s.UnevaluatedItems, s.ContentSchema, s.Items2020}
	out = append(out, s.AllOf...)
	out = append(out, s.AnyOf...)
	out = append(out, s.OneOf...)
	out = append(out, s.PrefixItems...)
	if s.DynamicRef != nil {
		out = append(out, s.DynamicRef.Ref)
	}
	for _, child := range s.PatternProperties {
		out = append(out, child)
	}
	for _, child := range s.DependentSchemas {
		out = append(out, child)
	}
	others := make([]any, 0, 3+len(s.Dependencies))
	others = append(others, s.AdditionalProperties, s.AdditionalItems, s.Items)
	for _, child := range s.Dependencies {
		others = append(others, child)
	}
	for _, child := range others {
		switch child := child.(type) {
		case *jsonschema.Schema:
			out = append(out, child)
		case []*jsonschema.Schema:
			out = append(out, child...)
		}
	}
	return out
}

// Inspect declarations too: unused definitions must not hide unsupported defaults from the compiled graph.
func checkDefaultDeclarations(value any, plain, property bool) error {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	if _, exists := object["default"]; exists && (!plain || !property) {
		return fmt.Errorf("default outside plain properties")
	}
	for keyword, child := range object {
		switch keyword {
		case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
			children, _ := child.(map[string]any)
			for _, node := range children {
				if err := checkDefaultDeclarations(node, plain && keyword == "properties", keyword == "properties"); err != nil {
					return err
				}
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			children, _ := child.([]any)
			for _, node := range children {
				if err := checkDefaultDeclarations(node, false, false); err != nil {
					return err
				}
			}
		case "items", "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties", "contains", "not", "if", "then", "else", "propertyNames", "contentSchema":
			if err := checkDefaultDeclarations(child, false, false); err != nil {
				return err
			}
		}
	}
	return nil
}
