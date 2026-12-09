package app

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCopyReceiptDecodesTypedDocumentAndAssetIdentities(t *testing.T) {
	root, document, file := uuid.New(), uuid.New(), uuid.New()
	raw, err := json.Marshal(map[string]any{"root": root, "documents": []any{map[string]any{
		"id": document, "engine": "yjs", "type": "excalidraw", "assets": map[string]uuid.UUID{"digest": file},
	}}})
	require.NoError(t, err)
	receipt, err := ParseCopyReceipt(raw)
	require.NoError(t, err)
	require.Equal(t, root, receipt.Root)
	require.Len(t, receipt.Documents, 1)
	require.Equal(t, document, receipt.Documents[0].ID)
	require.Equal(t, file, receipt.Documents[0].Assets["digest"])
}

func TestCopyReceiptDecodesUUIDTypes(t *testing.T) {
	for _, invalid := range []struct {
		name     string
		document any
		asset    any
	}{
		{"malformed_document", "not-a-uuid", uuid.New()},
		{"malformed_asset", uuid.New(), "not-a-uuid"},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"root": uuid.New(), "documents": []any{map[string]any{
				"id": invalid.document, "engine": "yjs", "type": "excalidraw", "assets": map[string]any{"digest": invalid.asset},
			}}})
			require.NoError(t, err)
			receipt, err := ParseCopyReceipt(raw)
			require.Error(t, err)
			require.Nil(t, receipt)
		})
	}
}
