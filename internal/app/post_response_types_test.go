package app

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPostResponsePolicyKeepsOnlyOfficeRestriction(t *testing.T) {
	legacy := "document"
	raw := json.RawMessage(`{"accept_new":true,"allowed_document_types":["office_sheet","excalidraw","office_text","richtext"]}`)
	allowed, err := normalizePostResponseTypes("text", "text", nil, &legacy, raw)
	require.NoError(t, err)
	require.Equal(t, []string{"collabora_document", "whiteboard", "collabora_document", "memo"}, allowed)

	stored, err := narrowPostDocumentPolicy("text", allowed, raw)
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

	authored, err := normalizePostResponseTypes("text", "text", []string{"memo", "memo", "link"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"memo", "memo", "link"}, authored)
	require.Empty(t, PostResponseKind("text", authored))

	_, err = normalizePostResponseTypes("text", "text", []string{"link"}, new("text"), nil)
	require.ErrorIs(t, err, errPostResponseKind)
}

func TestPostResponsePolicyDoesNotStoreFullOfficeDefault(t *testing.T) {
	allowed := []string{"collabora_document"}
	stored, err := narrowPostDocumentPolicy("text", allowed, json.RawMessage(`{"allowed_document_types":["office_text","office_sheet","office_slides","office_drawing","pdf"]}`))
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
	allowed, err := normalizePostResponseTypes("text", "text", nil, new("document"), raw)
	require.NoError(t, err)
	require.Len(t, allowed, len(types))
	stored, err := narrowPostDocumentPolicy("text", allowed, raw)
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
			_, err := normalizePostResponseTypes("text", "text", []string{test.token}, nil, test.policy)
			require.ErrorIs(t, err, errPostDocumentType)
		})
	}

	choices := []string{"whiteboard", "collabora_document"}
	policy := json.RawMessage(`{"allowed_document_types":["office_text"]}`)
	allowed, err := normalizePostResponseTypes("text", "text", choices, nil, policy)
	require.NoError(t, err)
	require.Equal(t, choices, allowed)
}
