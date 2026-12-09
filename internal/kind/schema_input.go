package kind

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
)

// ResolveInputRefs resolves startup declarations to schemas already compiled in this cache.
func (s *Schemas) ResolveInputRefs(refs map[string]json.RawMessage) error {
	if s == nil {
		return fmt.Errorf("no compiled registry for input schema references")
	}
	resolved := make(map[string]string, len(refs))
	for _, key := range slices.Sorted(maps.Keys(refs)) {
		var target struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		}
		decoder := json.NewDecoder(bytes.NewReader(refs[key]))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&target); err != nil {
			return fmt.Errorf("input_schema_ref %s: %w", key, err)
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			return fmt.Errorf("input_schema_ref %s: trailing JSON", key)
		}
		if target.Namespace == "" || target.Name == "" {
			return fmt.Errorf("input_schema_ref %s: namespace and name are required", key)
		}
		selected := target.Namespace + "/" + target.Name
		if s.byRow[selected] == nil {
			return fmt.Errorf("input_schema_ref %s: no compiled value_schema for %s", key, selected)
		}
		resolved[key] = selected
	}
	s.inputRefs = resolved
	return nil
}

// ValidateInput uses an explicit input reference, otherwise the row's own value_schema.
func (s *Schemas) ValidateInput(namespace, name string, raw []byte) error {
	key := namespace + "/" + name
	if s != nil {
		if selected, ok := s.inputRefs[key]; ok {
			key = selected
		}
	}
	return s.validateKey(key, raw)
}
