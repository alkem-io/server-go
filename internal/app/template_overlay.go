package app

import (
	"encoding/json"

	"github.com/alkem-io/server-go/internal/domain"
)

func overlayTemplateRootProfile(source, supplied json.RawMessage) (json.RawMessage, error) {
	var profile, override map[string]json.RawMessage
	if json.Unmarshal(source, &profile) != nil || profile == nil ||
		json.Unmarshal(supplied, &override) != nil || override == nil {
		return nil, domain.ErrInvalid
	}
	for key, value := range override {
		profile[key] = value
	}
	return json.Marshal(profile)
}
