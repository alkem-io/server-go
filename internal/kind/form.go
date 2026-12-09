package kind

import "context"

// formHandler is the kind handler for post_kind='form' (handler='form').
// form posts hold the question set; answers live in form_response children.
type formHandler struct{ Default }

func init() { RegisterPost("form", formHandler{}) }

func (formHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, normalizeFormDefinition)
}

func (formHandler) Export(input ExportInput) ExportFields {
	switch input.ResponseReaders {
	case "admin":
		return ExportFields{ResponseRead: "admins"}
	case "member":
		return ExportFields{ResponseRead: "all"}
	default:
		return ExportFields{ResponseRead: "own"}
	}
}

// formResponseHandler is the kind handler for post_kind='form_response' (handler='form_response').
// form_response posts are responses to a form; their core.form_answers section holds submitted snapshots.
type formResponseHandler struct{ Default }

func init() { RegisterPost("form_response", formResponseHandler{}) }

func (formResponseHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, snapshotFormSubmission)
}
