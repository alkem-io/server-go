package kind

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Schemas is the registry's ONE JSON Schema evaluator: every attribute_type.value_schema compiles
// at startup under draft 2020-12, pinned because the rows declare no $schema, and a document is validated against its
// row's schema. No second validator exists beside it.
type Schemas struct {
	byRow     map[string]*jsonschema.Schema
	defaults  map[*jsonschema.Schema]any
	inputRefs map[string]string
}

// CompileSchemas compiles every row's schema (keyed namespace/name); one that does not compile fails startup.
func CompileSchemas(rows map[string][]byte) (*Schemas, error) {
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	s := &Schemas{byRow: make(map[string]*jsonschema.Schema, len(rows)), defaults: make(map[*jsonschema.Schema]any)}
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(rows[key]))
		if err != nil {
			return nil, fmt.Errorf("value_schema %s: %w", key, err)
		}
		if err := checkDefaultDeclarations(doc, true, false); err != nil {
			return nil, fmt.Errorf("value_schema %s: %w", key, err)
		}
		url := "mem://registry/" + key
		if err := c.AddResource(url, doc); err != nil {
			return nil, fmt.Errorf("value_schema %s: %w", key, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		compiled, err := c.Compile("mem://registry/" + key)
		if err != nil {
			return nil, fmt.Errorf("value_schema %s: %w", key, err)
		}
		s.byRow[key] = compiled
		if err := s.collectDefaults(defaultPosition{schema: compiled, plain: true}, make(map[defaultPosition]bool)); err != nil {
			return nil, fmt.Errorf("value_schema %s: %w", key, err)
		}
	}
	return s, nil
}

// Validate checks a JSON document against the schema of row namespace/name; a row without one fails closed.
func (s *Schemas) Validate(namespace, name string, doc []byte) error {
	key := namespace + "/" + name
	return s.validateKey(key, doc)
}

func (s *Schemas) validateKey(key string, doc []byte) error {
	if s == nil || s.byRow[key] == nil {
		return fmt.Errorf("no compiled value_schema for %s", key)
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return s.byRow[key].Validate(v)
}

// NormalizePatch normalizes the supplied top-level properties of a row value: each supplied property takes its own
// declared defaults, an absent one stays absent (the stored value keeps it), and the patch is validated.
func (s *Schemas) NormalizePatch(namespace, name string, raw []byte) (json.RawMessage, error) {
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
		return nil, fmt.Errorf("%s: a patch is an object", key)
	}
	for property, child := range object {
		if declared := s.byRow[key].Properties[property]; declared != nil {
			s.applyDefaults(declared, child)
		}
	}
	if err := s.byRow[key].Validate(value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// ReadOnly lists the top-level properties the row's schema declares readOnly: values the system owns, never input.
func (s *Schemas) ReadOnly(namespace, name string) []string {
	if s == nil || s.byRow[namespace+"/"+name] == nil {
		return nil
	}
	schema := s.byRow[namespace+"/"+name]
	var names []string
	for property, declared := range schema.Properties {
		if declared.ReadOnly {
			names = append(names, property)
		}
	}
	return names
}
