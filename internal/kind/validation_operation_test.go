package kind

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidationOperationsSeparateCreationAndEdits(t *testing.T) {
	for _, name := range []string{"text", "document", "event", "poll", "form", "form_response", "contributors", "spaces"} {
		t.Run(name, func(t *testing.T) {
			handler := Post(name)
			for _, input := range []ValidateInput{
				{Operation: OperationCreate, Blueprint: json.RawMessage(`{}`), Current: &Node{}},
				{Operation: OperationUpdate, Edit: &PostEdit{}},
				{Operation: OperationUpdate, Current: &Node{}, Edit: &PostEdit{}, Blueprint: json.RawMessage(`{}`)},
			} {
				_, err := handler.Validate(context.Background(), input)
				require.ErrorIs(t, err, ErrValidateOperands)
			}
			edit := &PostEdit{Content: json.RawMessage(`{}`)}
			result, err := handler.Validate(context.Background(), ValidateInput{Operation: OperationUpdate, Current: &Node{Data: json.RawMessage(`{"answers":"not submit input"}`)}, Edit: edit})
			require.NoError(t, err)
			require.Same(t, edit, result.Edit, "stored snapshots are not parsed or transformed")
		})
	}
}
