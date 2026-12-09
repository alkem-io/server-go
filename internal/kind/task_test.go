package kind

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestTaskProjectionPreservesRosterDenialAndRejectsInvalidStoredState(t *testing.T) {
	id := uuid.New()
	handler := taskHandler{}
	for _, input := range []string{`null`, `{}`, `{"done":"false"}`, `{"done":null}`, `{"done":false,"dueAt":"infinity"}`} {
		_, err := handler.Resolve(context.Background(), Node{ID: id, Data: json.RawMessage(input)})
		require.ErrorIs(t, err, domain.ErrInvalid, input)
	}
	for _, allowed := range []bool{false, true} {
		raw, err := json.Marshal(map[string]any{"done": false, "assignees": []uuid.UUID{id}, "taskCanReadUsers": allowed})
		require.NoError(t, err)
		output, err := handler.Resolve(context.Background(), Node{ID: id, Data: raw})
		require.NoError(t, err)
		var value TaskData
		require.NoError(t, json.Unmarshal(output, &value))
		require.Equal(t, "TaskContent", value.Typename)
		require.False(t, value.Done)
		if allowed {
			require.Equal(t, []uuid.UUID{id}, value.Assignees)
		} else {
			require.Nil(t, value.Assignees)
		}
	}
	output, err := handler.Resolve(context.Background(), Node{ID: id, Data: json.RawMessage(`{"done":true,"taskCanReadUsers":true,"assignees":[]}`)})
	require.NoError(t, err)
	require.Contains(t, string(output), `"assignees":[]`)
}
