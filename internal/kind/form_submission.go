package kind

import (
	"encoding/json"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type formOption struct {
	ID    uuid.UUID `json:"id"`
	Label string    `json:"label"`
}
type formQuestion struct {
	ID          uuid.UUID    `json:"id"`
	Prompt      string       `json:"prompt"`
	Explanation *string      `json:"explanation,omitempty"`
	Type        string       `json:"type"`
	Required    bool         `json:"required,omitempty"`
	Options     []formOption `json:"options,omitempty"`
}
type submittedFormAnswer struct {
	QuestionID        uuid.UUID   `json:"questionID"`
	Text              *string     `json:"text"`
	SelectedOptionIDs []uuid.UUID `json:"selectedOptionIDs"`
}
type formAnswerSnapshot struct {
	QuestionID      uuid.UUID    `json:"questionID"`
	Prompt          string       `json:"prompt"`
	Type            string       `json:"type"`
	Text            *string      `json:"text,omitempty"`
	SelectedOptions []formOption `json:"selectedOptions,omitempty"`
}

func snapshotFormSubmission(input ValidateInput) (Blueprint, error) {
	if input.Parent == nil || input.Parent.EntityType != "post" || input.Parent.Kind != "form" {
		return nil, domain.ErrInvalid
	}
	var definition struct {
		Questions []formQuestion `json:"questions"`
	}
	if json.Unmarshal(input.Parent.Data, &definition) != nil {
		return nil, domain.ErrInvalid
	}
	var options struct {
		Form struct {
			AnswerMaxUTF16 map[string]int `json:"answer_max_utf16"`
		} `json:"form"`
	}
	if json.Unmarshal(input.Options, &options) != nil {
		return nil, domain.ErrInvalid
	}
	return rewriteBlueprintRoot(input.Blueprint, "form_response", func(root, _ map[string]json.RawMessage) error {
		return rewriteSubmissionAttributes(root, definition.Questions, options.Form.AnswerMaxUTF16)
	})
}

func rewriteSubmissionAttributes(root map[string]json.RawMessage, questions []formQuestion, limits map[string]int) error {
	var attributes []map[string]json.RawMessage
	if json.Unmarshal(root["attributes"], &attributes) != nil {
		return domain.ErrInvalid
	}
	found := false
	for _, attribute := range attributes {
		var name string
		if json.Unmarshal(attribute["type"], &name) != nil {
			return domain.ErrInvalid
		}
		if name != "core.form_answers" {
			continue
		}
		if found {
			return domain.ErrInvalid
		}
		found = true
		snapshot, err := canonicalFormAnswers(questions, attribute["value"], limits)
		if err != nil {
			return err
		}
		attribute["value"], err = json.Marshal(snapshot)
		if err != nil {
			return err
		}
	}
	if !found {
		return domain.ErrInvalid
	}
	var err error
	root["attributes"], err = json.Marshal(attributes)
	return err
}

func canonicalFormAnswers(questions []formQuestion, raw json.RawMessage, limits map[string]int) ([]formAnswerSnapshot, error) {
	var submitted []submittedFormAnswer
	if json.Unmarshal(raw, &submitted) != nil || string(raw) == "null" {
		return nil, domain.ErrInvalid
	}
	definitions := make(map[uuid.UUID]formQuestion, len(questions))
	for _, question := range questions {
		definitions[question.ID] = question
	}
	seen := make(map[uuid.UUID]bool, len(submitted))
	snapshots := make(map[uuid.UUID]formAnswerSnapshot, len(submitted))
	for _, answer := range submitted {
		question, exists := definitions[answer.QuestionID]
		if !exists || seen[answer.QuestionID] {
			return nil, domain.ErrInvalid
		}
		seen[answer.QuestionID] = true
		snapshot, err := snapshotFormAnswer(question, answer, limits)
		if err != nil {
			return nil, err
		}
		if snapshot != nil {
			snapshots[answer.QuestionID] = *snapshot
		}
	}
	result := make([]formAnswerSnapshot, 0, len(snapshots))
	for _, question := range questions {
		snapshot, exists := snapshots[question.ID]
		if !exists && question.Required {
			return nil, domain.ErrInvalid
		}
		if exists {
			result = append(result, snapshot)
		}
	}
	if len(result) == 0 {
		return nil, domain.ErrInvalid
	}
	return result, nil
}

func snapshotFormAnswer(question formQuestion, answer submittedFormAnswer, limits map[string]int) (*formAnswerSnapshot, error) {
	snapshot := &formAnswerSnapshot{QuestionID: question.ID, Prompt: question.Prompt, Type: question.Type}
	switch question.Type {
	case "short_text", "long_text":
		limit, exists := limits[question.Type]
		if !exists || limit <= 0 || len(answer.SelectedOptionIDs) > 0 {
			return nil, domain.ErrInvalid
		}
		if answer.Text == nil {
			return nil, nil
		}
		if len(utf16.Encode([]rune(*answer.Text))) > limit {
			return nil, domain.ErrInvalid
		}
		if strings.TrimSpace(*answer.Text) == "" {
			return nil, nil
		}
		snapshot.Text = answer.Text
	case "single_choice", "multiple_choice":
		if answer.Text != nil && *answer.Text != "" {
			return nil, domain.ErrInvalid
		}
		if len(answer.SelectedOptionIDs) == 0 {
			return nil, nil
		}
		selected, err := snapshotFormOptions(question, answer.SelectedOptionIDs)
		if err != nil {
			return nil, err
		}
		snapshot.SelectedOptions = selected
	default:
		return nil, domain.ErrInvalid
	}
	return snapshot, nil
}

func snapshotFormOptions(question formQuestion, ids []uuid.UUID) ([]formOption, error) {
	if question.Type == "single_choice" && len(ids) != 1 {
		return nil, domain.ErrInvalid
	}
	selected := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if selected[id] {
			return nil, domain.ErrInvalid
		}
		selected[id] = true
	}
	result := make([]formOption, 0, len(ids))
	for _, option := range question.Options {
		if selected[option.ID] {
			result = append(result, option)
			delete(selected, option.ID)
		}
	}
	if len(selected) > 0 {
		return nil, domain.ErrInvalid
	}
	return result, nil
}

// ValidatePostResponseDefaults checks the stored defaults carried by a post.
func ValidatePostResponseDefaults(schemas *Schemas, name string, raw json.RawMessage) error {
	if name == "form" {
		return schemas.Validate("post_kind", "form_response_defaults", raw)
	}
	var defaults map[string]*string
	if json.Unmarshal(raw, &defaults) != nil {
		return domain.ErrInvalid
	}
	for key, value := range defaults {
		if value == nil || key != "display_name" && key != "description" {
			return domain.ErrInvalid
		}
	}
	return nil
}

// NormalizePostResponseDefaults normalizes and validates the new defaults in an edit: the form's text is trimmed first,
// so its length caps count what is stored, as they do when the form is created.
func NormalizePostResponseDefaults(schemas *Schemas, name string, raw json.RawMessage) (json.RawMessage, error) {
	if name == "form" {
		var err error
		if raw, err = normalizeFormQuestions(raw, false); err != nil {
			return nil, err
		}
	}
	if err := ValidatePostResponseDefaults(schemas, name, raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func normalizeFormDefinition(input ValidateInput) (Blueprint, error) {
	return rewriteBlueprintRoot(input.Blueprint, "form", func(_ map[string]json.RawMessage, data map[string]json.RawMessage) error {
		var err error
		data["response_defaults"], err = normalizeFormQuestions(data["response_defaults"], input.Copy)
		return err
	})
}

func normalizeFormQuestions(raw json.RawMessage, copyDefinition bool) (json.RawMessage, error) {
	var definition map[string]json.RawMessage
	var questions []formQuestion
	if json.Unmarshal(raw, &definition) != nil || json.Unmarshal(definition["questions"], &questions) != nil {
		return nil, domain.ErrInvalid
	}
	if !formIdentitiesNamed(definition["questions"], copyDefinition) {
		return nil, domain.ErrInvalid
	}
	for _, key := range []string{"title", "description"} { // trimmed, blank stored as none (legacy callout.form.service.ts:52-53)
		var text string
		if json.Unmarshal(definition[key], &text) != nil {
			continue
		}
		delete(definition, key)
		if text = strings.TrimSpace(text); text != "" {
			definition[key], _ = json.Marshal(text)
		}
	}
	seen := make(map[uuid.UUID]bool, len(questions))
	for index := range questions {
		question := &questions[index]
		if seen[question.ID] {
			return nil, domain.ErrInvalid
		}
		seen[question.ID] = true
		question.Prompt = strings.TrimSpace(question.Prompt)
		if question.Explanation != nil {
			trimmed := strings.TrimSpace(*question.Explanation)
			question.Explanation = nil
			if trimmed != "" {
				question.Explanation = &trimmed
			}
		}
		if err := normalizeFormOptions(question.Options); err != nil {
			return nil, err
		}
		if copyDefinition {
			question.ID = uuid.Must(uuid.NewV7())
			for i := range question.Options {
				question.Options[i].ID = uuid.Must(uuid.NewV7())
			}
		}
	}
	var err error
	definition["questions"], err = json.Marshal(questions)
	if err != nil {
		return nil, err
	}
	return json.Marshal(definition)
}

// formIdentitiesNamed reports whether every question and option of an edited definition names its id; a copy is given new
// ones and needs none. The typed decode turns an absent id into the zero id, which the schema then takes for a valid one,
// so the key is checked here.
func formIdentitiesNamed(raw json.RawMessage, copyDefinition bool) bool {
	if copyDefinition {
		return true
	}
	var questions []struct {
		ID      json.RawMessage `json:"id"`
		Options []struct {
			ID json.RawMessage `json:"id"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &questions) != nil {
		return false
	}
	named := func(id json.RawMessage) bool { return len(id) != 0 && string(id) != "null" }
	for _, question := range questions {
		if !named(question.ID) {
			return false
		}
		for _, option := range question.Options {
			if !named(option.ID) {
				return false
			}
		}
	}
	return true
}

func normalizeFormOptions(options []formOption) error {
	ids := make(map[uuid.UUID]bool, len(options))
	labels := make(map[string]bool, len(options))
	for index := range options {
		option := &options[index]
		option.Label = strings.TrimSpace(option.Label)
		if ids[option.ID] || labels[option.Label] {
			return domain.ErrInvalid
		}
		ids[option.ID] = true
		labels[option.Label] = true
	}
	return nil
}
