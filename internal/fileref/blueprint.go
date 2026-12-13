package fileref

import "encoding/json"

// BlueprintForStorage gives valid file bindings the canonical spelling used by the blueprint planner.
// Invalid bindings stay in the document so its validator can refuse them.
func BlueprintForStorage(raw json.RawMessage, origin string) json.RawMessage {
	var document, bindings map[string]json.RawMessage
	var assets map[string]string
	if json.Unmarshal(raw, &document) != nil || json.Unmarshal(document["bindings"], &bindings) != nil ||
		json.Unmarshal(bindings["assets"], &assets) != nil {
		return raw
	}
	changed := false
	for key, value := range assets {
		if locator, ok := Parse(value, origin); ok {
			canonical := Prefix + locator.ID.String()
			assets[key], changed = canonical, changed || canonical != value
		}
	}
	if !changed {
		return raw
	}
	bindings["assets"], _ = json.Marshal(assets)
	document["bindings"], _ = json.Marshal(bindings)
	encoded, _ := json.Marshal(document)
	return encoded
}
