package kind

import "context"

// spacesHandler is the kind handler for post_kind='spaces' (handler='spaces').
// spaces posts are read-time computed (computed=true); their blueprint is the
// display configuration only.
type spacesHandler struct{ Default }

func init() { RegisterPost("spaces", spacesHandler{}) }

func (spacesHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, requireJSONObject)
}
