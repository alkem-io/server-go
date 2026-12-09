package kind

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOverridesPreservesEffectiveSettings(t *testing.T) {
	const declaration = `{"type":"object","properties":{
 "flag":{"type":"boolean","default":true},
 "optional":{"type":["boolean","null"],"default":true},
 "nested":{"type":"object","properties":{"enabled":{"type":"boolean","default":true}}},
 "dashboard":{"type":"object","default":{},"properties":{"enabled":{"type":"boolean","default":true}}},
 "security":{"type":"object","default":{"enabled":false},"properties":{"enabled":{"type":"boolean","default":true}}},
 "items":{"type":"array","default":[true]}}}`
	s, err := CompileSchemas(map[string][]byte{"core/settings": []byte(declaration)})
	require.NoError(t, err)
	for _, test := range []struct{ input, want string }{
		{`{"flag":true,"dashboard":{"enabled":true},"items":[true]}`, `{}`},
		{`{"flag":false,"optional":null,"dashboard":{"enabled":false}}`, `{"flag":false,"optional":null,"dashboard":{"enabled":false}}`},
		{`{"nested":{"enabled":true},"security":{"enabled":true}}`, `{"nested":{},"security":{}}`},
		{`{"security":{"enabled":false},"items":[false]}`, `{"items":[false]}`},
	} {
		sparse, err := s.Overrides("core", "settings", []byte(test.input))
		require.NoError(t, err)
		require.JSONEq(t, test.want, string(sparse))
		before, err := s.Normalize("core", "settings", []byte(test.input))
		require.NoError(t, err)
		after, err := s.Normalize("core", "settings", sparse)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	for _, input := range []string{`null`, `[]`, `{`, `{} {}`} {
		_, err := s.Overrides("core", "settings", []byte(input))
		require.Error(t, err)
	}
	_, err = s.Overrides("core", "unknown", []byte(`{}`))
	require.Error(t, err)
	updated, err := CompileSchemas(map[string][]byte{
		"core/settings": []byte(`{"properties":{"flag":{"type":"boolean","default":false}}}`),
	})
	require.NoError(t, err)
	value, err := updated.Normalize("core", "settings", []byte(`{}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"flag":false}`, string(value))
}

func TestNormalizeMaterializesOnlyMissingPlainPropertyDefaults(t *testing.T) {
	s, err := CompileSchemas(map[string][]byte{"entity_type/post.response_policy": []byte(`{
 "type":"object","additionalProperties":false,
 "properties":{
  "comments_on_responses":{"type":"boolean","default":true},
  "optional":{"type":["boolean","null"],"default":true},
  "nested":{"type":"object","properties":{"enabled":{"type":"boolean","default":true}}},
  "new_object":{"type":"object","default":{},"properties":{"enabled":{"type":"boolean","default":true}}},
  "list":{"type":"array","default":[{"count":9007199254740993}]}
 }}`)})
	require.NoError(t, err)
	for _, test := range []struct{ input, expected string }{
		{`{}`, `{"comments_on_responses":true,"optional":true,"new_object":{"enabled":true},"list":[{"count":9007199254740993}]}`},
		{`{"comments_on_responses":false,"optional":null,"nested":{}}`, `{"comments_on_responses":false,"optional":null,"nested":{"enabled":true},"new_object":{"enabled":true},"list":[{"count":9007199254740993}]}`},
	} {
		input := json.RawMessage(test.input)
		result, err := s.Normalize("entity_type", "post.response_policy", input)
		require.NoError(t, err)
		require.JSONEq(t, test.expected, string(result))
		require.Equal(t, test.input, string(input), "caller input must not be mutated")
		require.Contains(t, string(result), "9007199254740993", "default numbers retain their precision")
		again, err := s.Normalize("entity_type", "post.response_policy", result)
		require.NoError(t, err)
		require.Equal(t, result, again)
	}
	for _, raw := range []string{`{"comments_on_responses":null}`, `{"comments_on_responses":"true"}`, `{"unknown":1}`, `null`, `{`, `{} {}`} {
		_, err := s.Normalize("entity_type", "post.response_policy", []byte(raw))
		require.Error(t, err, raw)
	}
	_, err = s.Normalize("entity_type", "unknown", []byte(`{}`))
	require.Error(t, err)
	_, err = (*Schemas)(nil).Normalize("entity_type", "post.response_policy", []byte(`{}`))
	require.Error(t, err)

	validationOnly, err := CompileSchemas(map[string][]byte{"ns/required": []byte(`{"type":"object","properties":{"flag":{"type":"boolean","default":true}},"required":["flag"]}`)})
	require.NoError(t, err)
	require.Error(t, validationOnly.Validate("ns", "required", []byte(`{}`)), "Validate must not apply defaults")
	normalized, err := validationOnly.Normalize("ns", "required", []byte(`{}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"flag":true}`, string(normalized))
}

func TestSchemaCompilationRejectsUnsupportedAndInvalidDefaults(t *testing.T) {
	for name, schema := range map[string]string{
		"root":                   `{"type":"object","default":{}}`,
		"invalid default":        `{"properties":{"flag":{"type":"boolean","default":"yes"}}}`,
		"allOf":                  `{"allOf":[{"properties":{"flag":{"default":true}}}]}`,
		"anyOf":                  `{"anyOf":[{"properties":{"flag":{"default":true}}}]}`,
		"oneOf":                  `{"oneOf":[{"properties":{"flag":{"default":true}}}]}`,
		"if":                     `{"if":{"properties":{"flag":{"default":true}}}}`,
		"then":                   `{"if":true,"then":{"properties":{"flag":{"default":true}}}}`,
		"else":                   `{"if":false,"else":{"properties":{"flag":{"default":true}}}}`,
		"items":                  `{"type":"array","items":{"properties":{"flag":{"default":true}}}}`,
		"prefixItems":            `{"prefixItems":[{"properties":{"flag":{"default":true}}}]}`,
		"patternProperties":      `{"patternProperties":{".*":{"default":{}}}}`,
		"unused definition":      `{"$defs":{"unused":{"properties":{"flag":{"default":true}}}}}`,
		"ref":                    `{"properties":{"source":{"properties":{"flag":{"default":true}}},"copy":{"$ref":"#/properties/source"}}}`,
		"ref cycle with default": `{"properties":{"flag":{"default":true},"next":{"$ref":"#"}}}`,
		"additionalProperties":   `{"additionalProperties":{"default":true}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := CompileSchemas(map[string][]byte{"ns/schema": []byte(schema)})
			require.ErrorContains(t, err, "default")
		})
	}
}

func TestNormalizeCompositionWithoutDefaultsStillUsesTheSameEvaluator(t *testing.T) {
	s, err := CompileSchemas(map[string][]byte{
		"ns/a": []byte(`{"type":"object","properties":{"flag":{"type":"boolean","default":true},"linked":{"$ref":"mem://registry/ns/z"}},"allOf":[{"required":["flag"]}]}`),
		"ns/z": []byte(`{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}`),
	})
	require.NoError(t, err)
	result, err := s.Normalize("ns", "a", []byte(`{"linked":{"value":7}}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"flag":true,"linked":{"value":7}}`, string(result))
	_, err = s.Normalize("ns", "a", []byte(`{"linked":{"value":false}}`))
	require.Error(t, err, "composition is validated even though it cannot supply defaults")
	_, err = CompileSchemas(map[string][]byte{
		"ns/a": []byte(`{"properties":{"linked":{"$ref":"mem://registry/ns/z"}}}`),
		"ns/z": []byte(`{"properties":{"value":{"default":true}}}`),
	})
	require.ErrorContains(t, err, "default", "cross-row references cannot hide defaults")
}

func TestSchemaReferencesCannotSmuggleDefaultsThroughComposition(t *testing.T) {
	for name, fragment := range map[string]string{
		"dynamic reference":     `"$dynamicRef":"#source"`,
		"pattern properties":    `"patternProperties":{".*":{"$ref":"#source"}}`,
		"dependent schemas":     `"dependentSchemas":{"trigger":{"$ref":"#source"}}`,
		"additional properties": `"additionalProperties":{"$ref":"#source"}`,
		"legacy dependencies":   `"$schema":"http://json-schema.org/draft-07/schema#","dependencies":{"trigger":{"$ref":"#/properties/source"}}`,
		"legacy tuple items":    `"$schema":"http://json-schema.org/draft-07/schema#","items":[{"$ref":"#/properties/source"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			schema := fmt.Sprintf(`{"properties":{"source":{"$anchor":"source","properties":{"flag":{"default":true}}}},%s}`, fragment)
			_, err := CompileSchemas(map[string][]byte{"ns/schema": []byte(schema)})
			require.ErrorContains(t, err, "default")
		})
	}
}

func TestNormalizeDefaultsAreIndependentAcrossConcurrentRequests(t *testing.T) {
	s, err := CompileSchemas(map[string][]byte{"ns/object": []byte(`{"type":"object","properties":{"payload":{"type":"object","default":{"items":[1,2]},"properties":{"flag":{"default":true}}}}}`)})
	require.NoError(t, err)
	var workers sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 20 {
				result, err := s.Normalize("ns", "object", []byte(`{}`))
				if err != nil {
					errors <- err
					return
				}
				if string(result) != `{"payload":{"flag":true,"items":[1,2]}}` {
					errors <- fmt.Errorf("shared default changed: %s", result)
					return
				}
				result[0] = 'x'
			}
		}()
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	declared := (*s.byRow["ns/object"].Properties["payload"].Default).(map[string]any)
	require.NotContains(t, declared, "flag", "normalizing must never mutate the cached declaration")
}
