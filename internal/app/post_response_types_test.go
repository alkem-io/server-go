package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestPostResponsePolicyKeepsOnlyOfficeRestriction(t *testing.T) {
	legacy := "document"
	raw := json.RawMessage(`{"accept_new":true,"allowed_document_types":["office_sheet","excalidraw","office_text","richtext"]}`)
	definition, err := decodePostResponseDefinition("text", raw)
	require.NoError(t, err)
	allowed, err := normalizePostResponseTypes("text", nil, &legacy, definition.documents)
	require.NoError(t, err)
	require.Equal(t, []string{"collabora_document", "whiteboard", "collabora_document", "memo"}, allowed)

	definition.narrow(allowed)
	stored, err := json.Marshal(definition.base)
	require.NoError(t, err)
	require.JSONEq(t, `{"accept_new":true,"allowed_document_types":["office_sheet","office_text"]}`, string(stored))
	for _, docType := range []string{"office_text", "office_sheet", "excalidraw", "richtext"} {
		require.NoError(t, AdmitPostResponseDocument(allowed, stored, docType))
	}
	require.ErrorIs(t, AdmitPostResponseDocument(allowed, stored, "office_slides"), errPostDocumentType)

	policy, err := ProjectPostResponsePolicy(stored, "text", allowed, "")
	require.NoError(t, err)
	projected, err := json.Marshal(policy)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(projected))

	source, err := json.Marshal(map[string]any{
		"content_kind": "text", "response_kind": legacy, "allowed_response_types": allowed, "response_policy": policy,
	})
	require.NoError(t, err)
	copied, err := overlayPostDefinition(source, source)
	require.NoError(t, err)
	var result creationPostData
	require.NoError(t, json.Unmarshal(copied, &result))
	require.Equal(t, allowed, result.AllowedResponseTypes)
	require.JSONEq(t, string(stored), string(result.ResponsePolicy))

	authored, err := normalizePostResponseTypes("text", []string{"memo", "memo", "link"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"memo", "memo", "link"}, authored)
	require.Empty(t, PostResponseKind("text", authored))

	_, err = normalizePostResponseTypes("text", []string{"link"}, new("text"), nil)
	require.ErrorIs(t, err, errPostResponseKind)
}

func TestPostResponsePolicyDoesNotStoreFullOfficeDefault(t *testing.T) {
	allowed := []string{"collabora_document"}
	definition, err := decodePostResponseDefinition("text", json.RawMessage(`{"allowed_document_types":["office_text","office_sheet","office_slides","office_drawing","pdf"]}`))
	require.NoError(t, err)
	definition.narrow(allowed)
	stored, err := json.Marshal(definition.base)
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(stored))
	policy, err := ProjectPostResponsePolicy(stored, "text", allowed, "")
	require.NoError(t, err)
	require.Equal(t, []string{"office_text", "office_sheet", "office_slides", "office_drawing", "pdf"}, policy["allowed_document_types"])
}

func TestPostResponsePolicyKeepsExplicitFullOfficeOrder(t *testing.T) {
	types := []string{"pdf", "office_text", "office_sheet", "office_slides", "office_drawing"}
	raw, err := json.Marshal(map[string]any{"allowed_document_types": types})
	require.NoError(t, err)
	definition, err := decodePostResponseDefinition("text", raw)
	require.NoError(t, err)
	allowed, err := normalizePostResponseTypes("text", nil, new("document"), definition.documents)
	require.NoError(t, err)
	require.Len(t, allowed, len(types))
	definition.narrow(allowed)
	stored, err := json.Marshal(definition.base)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(stored))
	policy, err := ProjectPostResponsePolicy(stored, "text", allowed, "")
	require.NoError(t, err)
	require.Equal(t, types, policy["allowed_document_types"])
}

func TestPostResponseTypesRejectsContradictoryDocumentPolicy(t *testing.T) {
	for _, test := range []struct {
		token  string
		policy json.RawMessage
	}{
		{"whiteboard", json.RawMessage(`{"allowed_document_types":["office_text"]}`)},
		{"collabora_document", json.RawMessage(`{"allowed_document_types":["excalidraw","office_text"]}`)},
	} {
		t.Run(test.token, func(t *testing.T) {
			definition, err := decodePostResponseDefinition("text", test.policy)
			require.NoError(t, err)
			_, err = normalizePostResponseTypes("text", []string{test.token}, nil, definition.documents)
			require.ErrorIs(t, err, errPostDocumentType)
		})
	}

	choices := []string{"whiteboard", "collabora_document"}
	policy := json.RawMessage(`{"allowed_document_types":["office_text"]}`)
	definition, err := decodePostResponseDefinition("text", policy)
	require.NoError(t, err)
	allowed, err := normalizePostResponseTypes("text", choices, nil, definition.documents)
	require.NoError(t, err)
	require.Equal(t, choices, allowed)
}

func TestPostResponseDefinitionNormalizesBeforeStoring(t *testing.T) {
	schemas := responsePolicyTestSchemas(t)

	raw := json.RawMessage(`{"read":"admins","accept_new":false,"ordinary":{"accept_new":false,"allowed_document_types":["office_sheet","excalidraw","office_text","richtext"]}}`)
	definition, err := decodePostResponseDefinition("form", raw)
	require.NoError(t, err)
	choices := []string{"collabora_document", "whiteboard", "collabora_document", "memo"}
	require.NoError(t, definition.normalize(schemas, "form", "form", choices, nil))
	policy, audience, err := definition.store("form", true, true)
	require.NoError(t, err)
	require.Equal(t, new("admin"), audience)
	require.Equal(t, choices, definition.allowed)
	require.Equal(t, []string{"office_sheet", "office_text"}, definition.documents)
	require.Equal(t, `{"accept_new":true,"comments_on_responses":true,"ordinary":{"accept_new":false,"allowed_document_types":["office_sheet","office_text"],"comments_on_responses":true}}`, string(policy))
	projected, err := ProjectPostResponsePolicy(policy, "form", choices, "admins")
	require.NoError(t, err)
	wire, err := json.Marshal(projected)
	require.NoError(t, err)
	require.Equal(t, `{"accept_new":true,"comments_on_responses":true,"ordinary":{"accept_new":false,"allowed_document_types":["office_sheet","excalidraw","office_text","richtext"],"comments_on_responses":true},"read":"admins"}`, string(wire))

	for _, test := range []struct {
		raw     string
		allowed []string
		want    error
		message string
	}{
		{`{"unknown":true,"ordinary":{"allowed_document_types":["none"]}}`, []string{"invalid"}, errPostDocumentType, "AKP03"},
		{`{"unknown":true,"ordinary":{"allowed_document_types":["office_text"]}}`, []string{"invalid"}, errPostResponseKind, "AKP02"},
		{`{"unknown":true,"ordinary":{"allowed_document_types":["office_text"]}}`, []string{"whiteboard"}, errPostDocumentType, "AKP03"},
		{`{"allowed_document_types":null}`, nil, errPostDocumentType, "response policy"},
		{`{"ordinary":null}`, nil, domain.ErrInvalid, "response policy"},
		{`{"ordinary":{"read":"own"}}`, nil, domain.ErrInvalid, "response policy"},
		{`{"unknown":true}`, nil, domain.ErrInvalid, "response policy"},
		{`{}`, nil, domain.ErrInvalid, "form reader audience"},
	} {
		definition, err := decodePostResponseDefinition("form", json.RawMessage(test.raw))
		if err == nil {
			err = definition.normalize(schemas, "form", "form", test.allowed, nil)
		}
		if err == nil {
			_, _, err = definition.store("form", true, false)
		}
		require.ErrorIs(t, err, test.want, test.raw)
		require.ErrorContains(t, err, test.message, test.raw)
	}
}

func TestPostResponsePolicyEditKeepsExplicitRestrictions(t *testing.T) {
	schemas := responsePolicyTestSchemas(t)
	for _, framing := range []string{"text", "form"} {
		t.Run(framing, func(t *testing.T) {
			old := json.RawMessage(`{"allowed_document_types":["office_text"]}`)
			if framing == "form" {
				old = wrapPostOrdinarySettings(old)
			}
			state := &PostWriteState{Kind: framing, Authoring: true, ResponsePolicy: old}
			for _, test := range []struct {
				name           string
				supplied       map[string]any
				selected, kept []string
				rejected       bool
			}{
				{"absent list drops inherited Office", map[string]any{"accept_new": false}, []string{"whiteboard"}, nil, false},
				{"explicit Office without admission", map[string]any{"allowed_document_types": []any{"office_text"}}, []string{"whiteboard"}, nil, true},
				{"explicit null", map[string]any{"allowed_document_types": nil}, []string{"whiteboard"}, nil, true},
				{"explicit empty", map[string]any{"allowed_document_types": []any{}}, []string{"whiteboard"}, nil, true},
				{"explicit whiteboard", map[string]any{"allowed_document_types": []any{"excalidraw"}}, []string{"whiteboard"}, nil, false},
				{"absent list retains admitted Office", map[string]any{}, []string{"whiteboard", "collabora_document"}, []string{"office_text"}, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					patch := test.supplied
					if framing == "form" {
						patch = map[string]any{"ordinary": patch}
					}
					definition, previous, priorErr, err := resolvePostPolicyEdit(schemas, state, &UpdatePostInput{ResponsePolicy: patch}, framing, test.selected, test.selected)
					if test.rejected {
						require.ErrorIs(t, err, errPostDocumentType)
						return
					}
					require.NoError(t, err)
					require.NoError(t, priorErr)
					require.Equal(t, []string{"office_text"}, previous)
					stored, _, err := definition.store(framing, false, false)
					require.NoError(t, err)
					got, err := responseDocumentTypes(framing, stored)
					require.NoError(t, err)
					require.Equal(t, test.kept, got)
				})
			}
		})
	}
}

func responsePolicyTestSchemas(t *testing.T) *kind.Schemas {
	t.Helper()
	schemas, err := kind.CompileSchemas(map[string][]byte{"entity_type/post.response_policy": []byte(`{
		"type":"object","additionalProperties":false,
		"properties":{
			"read":{"enum":["all","admins","own"]},
			"accept_new":{"type":"boolean"},
			"comments_on_responses":{"type":"boolean","default":true},
			"allowed_document_types":{"type":"array","items":{"type":"string"},"minItems":1}
		}
	}`)})
	require.NoError(t, err)
	return schemas
}
