package kind

import (
	"encoding/json"
	"slices"

	"github.com/alkem-io/server-go/internal/domain"
)

func normalizeContributorsBlueprint(input ValidateInput) (Blueprint, error) {
	return rewriteBlueprintRoot(input.Blueprint, "contributors", func(_ map[string]json.RawMessage, data map[string]json.RawMessage) error {
		var settings map[string]any
		if json.Unmarshal(data["settings"], &settings) != nil || settings == nil {
			return domain.ErrInvalid
		}
		normalizeContributorsSettings(settings)
		var err error
		data["settings"], err = json.Marshal(settings)
		return err
	})
}

func normalizeContributorsSettings(settings map[string]any) {
	types := stringList(settings["types"])
	if len(types) > 0 {
		dt, _ := settings["default_type"].(string)
		if !slices.Contains(types, dt) {
			settings["default_type"] = types[0]
		}
	}
	if _, ok := settings["view"].(string); !ok {
		settings["view"] = "list"
	}
	if !slices.Contains(types, "user") && !slices.Contains(types, "organization") {
		settings["view"] = "list" // a map view is meaningless for a VC-only set
	}
}

func stringList(v any) []string {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
