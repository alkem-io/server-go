package app_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestCopyReceiptDecodesUUIDsAtTheBoundary(t *testing.T) {
	root, document, file := uuid.New(), uuid.New(), uuid.New()
	receipt := map[string]any{"root": root, "documents": []any{map[string]any{"id": document, "assets": map[string]uuid.UUID{"digest": file}}}}
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	result, err := app.ParseCopyReceipt(raw)
	require.NoError(t, err)
	require.Equal(t, root, result.Root)
	require.Equal(t, document, result.Documents[0].ID)
	require.Equal(t, file, result.Documents[0].Assets["digest"])
	for _, raw := range []string{
		`{"root":"junk"}`,
		`{"root":"` + root.String() + `","documents":[{"id":"junk"}]}`,
		`{"root":"` + root.String() + `","documents":[{"id":"` + document.String() + `","assets":{"digest":"junk"}}]}`,
	} {
		_, err := app.ParseCopyReceipt(json.RawMessage(raw))
		require.Error(t, err)
	}
}

func TestCopyReceiptRejectsOverflowingArtifactVersion(t *testing.T) {
	for _, version := range []json.Number{"1", "9223372036854775808"} {
		raw, err := json.Marshal(map[string]any{"root": uuid.New(), "documents": []any{map[string]any{
			"id": uuid.New(), "artifact": map[string]any{"format_version": version},
		}}})
		require.NoError(t, err)
		result, err := app.ParseCopyReceipt(raw)
		if version == "1" {
			require.NoError(t, err)
			require.Equal(t, 1, result.Documents[0].Artifact.FormatVersion)
		} else {
			require.Error(t, err)
			require.Nil(t, result)
		}
	}
}
