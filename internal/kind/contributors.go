package kind

import (
	"context"
	"encoding/json"

	"github.com/alkem-io/server-go/internal/domain"
)

// contributorsHandler is the kind handler for post_kind='contributors' (handler='contributors').
// contributors posts are read-time computed (computed=true); their blueprint is the
// display configuration only (no content authored by the creator).
type contributorsHandler struct{ Default }

func init() { RegisterPost("contributors", contributorsHandler{}) }

func (contributorsHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	result, err := validatePostOperation(input, normalizeContributorsBlueprint)
	if err != nil || result.Edit == nil || result.Edit.Settings == nil {
		return result, err
	}
	var settings map[string]any
	if json.Unmarshal(result.Edit.Settings, &settings) != nil || settings == nil {
		return ValidateResult{}, domain.ErrInvalid
	}
	normalizeContributorsSettings(settings)
	raw, err := json.Marshal(settings)
	if err != nil {
		return ValidateResult{}, err
	}
	edit := *result.Edit
	edit.Settings = raw
	result.Edit = &edit
	return result, nil
}
