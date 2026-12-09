package kind

import "context"

// eventHandler is the kind handler for post_kind='event' (handler='event').
type eventHandler struct{ Default }

func init() { RegisterPost("event", eventHandler{}) }

func (eventHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, requireJSONObject)
}

func (eventHandler) Export(input ExportInput) ExportFields {
	return ExportFields{RollUp: &input.RollUp}
}
