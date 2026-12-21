package kind

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func creationBlueprint(t *testing.T, data any, attributes any) Blueprint {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"v": 1, "root": "root", "nodes": []any{map[string]any{
			"key": "root", "type": "post", "profile": map[string]any{"display_name": "Kept title"},
			"data": data, "attributes": attributes,
		}},
	})
	require.NoError(t, err)
	return raw
}

func creationRoot(t *testing.T, raw Blueprint) map[string]json.RawMessage {
	t.Helper()
	var envelope struct {
		Nodes []map[string]json.RawMessage `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	require.Len(t, envelope.Nodes, 1)
	return envelope.Nodes[0]
}

func TestContributorsTypedValidationNormalizesOnlyAuthoredSettings(t *testing.T) {
	ctx := context.Background()
	handler := Post("contributors")
	for _, settings := range []string{
		`{"types":["organization","user"]}`,
		`{"types":["organization"],"default_type":"user"}`,
		`{"types":["virtual_contributor"],"view":"map"}`,
		`{"types":["virtual_contributor","virtual_contributor"],"view":"map"}`,
	} {
		blueprint := creationBlueprint(t, map[string]any{"content_kind": "contributors", "settings": json.RawMessage(settings)}, []any{})
		created, err := handler.Validate(ctx, ValidateInput{Operation: OperationCreate, Blueprint: blueprint})
		require.NoError(t, err)
		root := creationRoot(t, created.Blueprint)
		require.JSONEq(t, `{"display_name":"Kept title"}`, string(root["profile"]))
		var data struct {
			Settings struct {
				Types       []string `json:"types"`
				DefaultType string   `json:"default_type"`
				View        string   `json:"view"`
			} `json:"settings"`
		}
		require.NoError(t, json.Unmarshal(root["data"], &data))
		require.Equal(t, data.Settings.Types[0], data.Settings.DefaultType)
		require.Equal(t, "list", data.Settings.View)
		edit := &PostEdit{Settings: json.RawMessage(settings), Content: json.RawMessage(`{"unchanged":true}`)}
		updated, err := handler.Validate(ctx, ValidateInput{Operation: OperationUpdate, Current: &Node{}, Edit: edit})
		require.NoError(t, err)
		require.JSONEq(t, string(edit.Content), string(updated.Edit.Content))
		require.Equal(t, settings, string(edit.Settings), "normalization does not mutate the caller's edit")
	}
	_, err := handler.Validate(ctx, ValidateInput{Operation: OperationUpdate, Current: &Node{}, Edit: &PostEdit{Settings: json.RawMessage(`null`)}})
	require.ErrorIs(t, err, domain.ErrInvalid)
}

func TestTypedValidationRejectsAmbiguousBlueprintRoots(t *testing.T) {
	for _, handler := range []string{"contributors", "form", "form_response"} {
		for _, raw := range []string{
			`{"root":"missing","nodes":[]}`,
			`{"root":"root","nodes":[{"key":42}]}`,
			`{"root":"root","nodes":[{"key":"root","type":"post","data":{"content_kind":"text"}}]}`,
			`{"root":"root","nodes":[{"key":"root","type":"document","data":{}}]}`,
		} {
			input := ValidateInput{Operation: OperationCreate, Blueprint: json.RawMessage(raw)}
			_, err := Post(handler).Validate(context.Background(), input)
			require.Error(t, err, "%s %s", handler, raw)
		}
	}
	root := `{"key":"root","type":"post","data":{"content_kind":"contributors","settings":{"types":["user"]}}}`
	for _, raw := range []string{
		`{"root":"root","nodes":[` + root + `,` + root + `]}`,
		`{"root":"root","nodes":[{"key":"root","type":"post","data":{"content_kind":"contributors","settings":[]}}]}`,
	} {
		_, err := Post("contributors").Validate(context.Background(), ValidateInput{Operation: OperationCreate, Blueprint: json.RawMessage(raw)})
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
	for _, raw := range []string{`null`, `[]`, `42`, `invalid JSON`} {
		_, err := Post("document").Validate(context.Background(), ValidateInput{Operation: OperationCreate, Blueprint: json.RawMessage(raw)})
		require.Error(t, err)
	}
}

func TestFormSnapshotRejectsAmbiguousOrMismatchedAnswers(t *testing.T) {
	question, choice, option := uuid.New(), uuid.New(), uuid.New()
	textQuestion := map[string]any{"id": question, "prompt": "Text", "type": "short_text"}
	choiceQuestion := map[string]any{"id": choice, "prompt": "Choice", "type": "multiple_choice", "options": []any{map[string]any{"id": option, "label": "Saved label"}}}
	questions := []any{textQuestion, choiceQuestion}
	textAnswer := map[string]any{"questionID": question, "text": "ok"}
	attribute := func(value any) map[string]any { return map[string]any{"type": "core.form_answers", "value": value} }
	for _, scenario := range []struct {
		name       string
		questions  []any
		attributes any
	}{
		{"missing answers", questions, []any{}},
		{"duplicate answer attributes", questions, []any{attribute([]any{}), attribute([]any{})}},
		{"invalid attribute carrier", questions, "not an array"},
		{"invalid attribute type", questions, []any{map[string]any{"type": 42}}},
		{"invalid answers", questions, []any{attribute(map[string]any{})}},
		{"unknown question", questions, []any{attribute([]any{map[string]any{"questionID": uuid.New(), "text": "ok"}})}},
		{"duplicate answered question", questions, []any{attribute([]any{textAnswer, textAnswer})}},
		{"choice supplied to text", questions, []any{attribute([]any{map[string]any{"questionID": question, "selectedOptionIDs": []uuid.UUID{option}}})}},
		{"text supplied to choice", questions, []any{attribute([]any{map[string]any{"questionID": choice, "text": "not a choice"}})}},
		{"duplicate multiple selection", questions, []any{attribute([]any{map[string]any{"questionID": choice, "selectedOptionIDs": []uuid.UUID{option, option}}})}},
		{"unknown question type", []any{map[string]any{"id": question, "prompt": "Unknown", "type": "unknown"}}, []any{attribute([]any{textAnswer})}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			parent, err := json.Marshal(map[string]any{"questions": scenario.questions})
			require.NoError(t, err)
			_, err = Post("form_response").Validate(context.Background(), ValidateInput{
				Operation: OperationCreate,
				Parent:    &Node{EntityType: "post", Kind: "form", Data: parent},
				Options:   json.RawMessage(`{"form":{"answer_max_utf16":{"short_text":8}}}`),
				Blueprint: creationBlueprint(t, map[string]any{"content_kind": "form_response"}, scenario.attributes),
			})
			require.ErrorIs(t, err, domain.ErrInvalid)
		})
	}
	// Missing optional answers are absent snapshots; unrelated attributes survive.
	parent, err := json.Marshal(map[string]any{"questions": questions})
	require.NoError(t, err)
	result, err := Post("form_response").Validate(context.Background(), ValidateInput{
		Operation: OperationCreate, Parent: &Node{EntityType: "post", Kind: "form", Data: parent},
		Options: json.RawMessage(`{"form":{"answer_max_utf16":{"short_text":8}}}`),
		Blueprint: creationBlueprint(t, map[string]any{"content_kind": "form_response"}, []any{
			map[string]any{"type": "core.about", "value": "Retained"},
			attribute([]any{textAnswer, map[string]any{"questionID": choice}}),
		}),
	})
	require.NoError(t, err)
	require.Contains(t, string(creationRoot(t, result.Blueprint)["attributes"]), "Retained")
}

func TestFormDefinitionRejectsDuplicateIdentityAndTrimmedLabels(t *testing.T) {
	question, option := uuid.New(), uuid.New()
	for _, questions := range [][]any{
		{map[string]any{"id": question}, map[string]any{"id": question}},
		{map[string]any{"id": question, "options": []any{map[string]any{"id": option, "label": "Yes"}, map[string]any{"id": uuid.New(), "label": " Yes "}}}},
	} {
		_, err := Post("form").Validate(context.Background(), ValidateInput{
			Operation: OperationCreate,
			Blueprint: creationBlueprint(t, map[string]any{"content_kind": "form", "response_defaults": map[string]any{"questions": questions}}, []any{}),
		})
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
	for _, defaults := range []any{[]any{}, "not an object"} {
		_, err := Post("form").Validate(context.Background(), ValidateInput{Operation: OperationCreate,
			Blueprint: creationBlueprint(t, map[string]any{"content_kind": "form", "response_defaults": defaults}, []any{}),
		})
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
}

func TestFormCreationAndSubmissionUseTypedParentSnapshot(t *testing.T) {
	ctx := context.Background()
	question, choice, option := uuid.New(), uuid.New(), uuid.New()
	explanation := "  Helpful hint  "
	definition := map[string]any{"questions": []any{
		map[string]any{"id": question, "prompt": "  Saved prompt  ", "explanation": explanation, "type": "short_text", "required": true},
		map[string]any{"id": choice, "prompt": "Choice", "type": "single_choice", "options": []any{map[string]any{"id": option, "label": "  Saved label  "}}},
	}}
	blueprint := creationBlueprint(t, map[string]any{"content_kind": "form", "response_defaults": definition}, []any{})
	result, err := Post("form").Validate(ctx, ValidateInput{Operation: OperationCreate, Blueprint: blueprint})
	require.NoError(t, err)
	var data struct {
		Defaults json.RawMessage `json:"response_defaults"`
	}
	require.NoError(t, json.Unmarshal(creationRoot(t, result.Blueprint)["data"], &data))
	require.Contains(t, string(data.Defaults), `"prompt":"Saved prompt"`)
	require.Contains(t, string(data.Defaults), `"explanation":"Helpful hint"`)
	require.Contains(t, string(data.Defaults), `"label":"Saved label"`)
	parent := &Node{EntityType: "post", Kind: "form", Data: data.Defaults}
	options := json.RawMessage(`{"form":{"answer_max_utf16":{"short_text":2,"long_text":8}}}`)
	answer := func(text string, ids []uuid.UUID) Blueprint {
		return creationBlueprint(t, map[string]any{"content_kind": "form_response"}, []any{map[string]any{
			"type": "core.form_answers", "value": []any{
				map[string]any{"questionID": question, "text": text, "prompt": "Caller cannot replace saved prompt"},
				map[string]any{"questionID": choice, "selectedOptionIDs": ids},
			},
		}})
	}
	input := ValidateInput{Operation: OperationCreate, Parent: parent, Options: options, Blueprint: answer("😀", []uuid.UUID{option})}
	submitted, err := Post("form_response").Validate(ctx, input)
	require.NoError(t, err)
	attributes := creationRoot(t, submitted.Blueprint)["attributes"]
	require.Contains(t, string(attributes), `"prompt":"Saved prompt"`)
	require.Contains(t, string(attributes), `"label":"Saved label"`)
	require.NotContains(t, string(attributes), "Caller cannot")
	for _, bad := range []Blueprint{answer("😀😀", nil), answer("", nil), answer("ok", []uuid.UUID{uuid.New()}), answer("ok", []uuid.UUID{option, option})} {
		input.Blueprint = bad
		_, err := Post("form_response").Validate(ctx, input)
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
	input.Parent = nil
	_, err = Post("form_response").Validate(ctx, input)
	require.ErrorIs(t, err, domain.ErrInvalid, "submission requires the observed parent definition")
	input.Parent, input.Options = parent, nil
	_, err = Post("form_response").Validate(ctx, input)
	require.ErrorIs(t, err, domain.ErrInvalid, "missing declared answer bounds fail closed")
}

// An edited form names the id of every question and option: an absent id would decode to the zero id, which the schema takes
// for a valid one, so the zero id is refused. A copy is given new ids, so it needs none.
func TestFormEditRefusesAQuestionOrOptionWithoutItsID(t *testing.T) {
	question, option := uuid.New(), uuid.New()
	for name, raw := range map[string]string{
		"question without an id":    `{"questions":[{"prompt":"Q","type":"short_text"}]}`,
		"question with a null id":   `{"questions":[{"id":null,"prompt":"Q","type":"short_text"}]}`,
		"question with the zero id": `{"questions":[{"id":"` + uuid.Nil.String() + `","prompt":"Q","type":"short_text"}]}`,
		"option without an id": `{"questions":[{"id":"` + question.String() + `","prompt":"Q","type":"single_choice","options":[{"label":"A"},{"id":"` +
			option.String() + `","label":"B"}]}]}`,
	} {
		_, err := normalizeFormQuestions(json.RawMessage(raw), false)
		require.ErrorIs(t, err, domain.ErrInvalid, name)
		_, err = normalizeFormQuestions(json.RawMessage(raw), true)
		require.NoError(t, err, name+" in a copy")
	}
	named := `{"questions":[{"id":"` + question.String() + `","prompt":" Q ","type":"single_choice","options":[{"id":"` + option.String() + `","label":" A "}]}]}`
	normalized, err := normalizeFormQuestions(json.RawMessage(named), false)
	require.NoError(t, err)
	require.Contains(t, string(normalized), `"prompt":"Q"`)
}

// A question or option property the schema does not name is refused, not dropped by the normalization that runs before
// the schema: a misspelled "required" must not turn into an optional question.
func TestFormEditRefusesAPropertyTheSchemaDoesNotName(t *testing.T) {
	question, option := uuid.New(), uuid.New()
	misspelled := "requ" + "ried"
	for name, raw := range map[string]string{
		"misspelled required":   `{"questions":[{"id":"` + question.String() + `","prompt":"Q","type":"short_text","` + misspelled + `":true}]}`,
		"unknown on a question": `{"questions":[{"id":"` + question.String() + `","prompt":"Q","type":"short_text","mandatory":true}]}`,
		"unknown on an option": `{"questions":[{"id":"` + question.String() + `","prompt":"Q","type":"single_choice","options":[{"id":"` + option.String() +
			`","label":"A","lable":"B"},{"id":"` + uuid.NewString() + `","label":"C"}]}]}`,
	} {
		for _, copied := range []bool{false, true} {
			_, err := normalizeFormQuestions(json.RawMessage(raw), copied)
			require.ErrorIs(t, err, domain.ErrInvalid, name)
		}
	}
}
