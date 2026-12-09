package kind

import "context"

// pollHandler is the kind handler for post_kind='poll' (handler='poll').
// Polls store their options as label rows (content_table='label').
type pollHandler struct{ Default }

func init() { RegisterPost("poll", pollHandler{}) }

func (pollHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, requireJSONObject)
}
