package kind

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestLinkContentSelectsOnlyDeclaredRoleAndPreservesURI(t *testing.T) {
	for _, role := range []string{"item", "cta"} {
		t.Run(role, func(t *testing.T) {
			chosen := map[string]any{"id": uuid.NewString(), "role": role, "uri": "  mailto:retained@example.test  ", "title": "Saved title"}
			input := map[string]any{"linkContent": map[string]any{"role": role, "min": 1, "max": 1}, "contentLinks": []any{map[string]any{"role": "reference", "uri": "https://not-content.test"}, chosen, map[string]any{"role": "other", "uri": ""}}}
			raw, err := json.Marshal(input)
			require.NoError(t, err)
			result, err := (linkHandler{}).Resolve(context.Background(), Node{ID: uuid.New(), Data: raw})
			require.NoError(t, err)
			var decoded struct {
				Typename string         `json:"__typename"`
				Link     map[string]any `json:"link"`
			}
			require.NoError(t, json.Unmarshal(result, &decoded))
			require.Equal(t, "LinkContent", decoded.Typename)
			require.Equal(t, chosen, decoded.Link)
		})
	}
}

func TestLinkContentRejectsMissingDuplicateOrUndeclaredSelection(t *testing.T) {
	for _, raw := range []string{
		`null`, `{}`, `{"linkContent":{"role":"item","min":0,"max":1}}`,
		`{"linkContent":{"role":"item","min":1,"max":1},"contentLinks":[{"role":"reference"}]}`,
		`{"linkContent":{"role":"cta","min":1,"max":1},"contentLinks":[{"role":"cta"},{"role":"cta"}]}`,
	} {
		_, err := (linkHandler{}).Resolve(context.Background(), Node{ID: uuid.New(), Data: json.RawMessage(raw)})
		require.ErrorIs(t, err, domain.ErrInvalid)
		require.ErrorContains(t, err, "link content")
	}
}
