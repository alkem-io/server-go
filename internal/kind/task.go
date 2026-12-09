package kind

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type taskHandler struct{ Default }

func init() { RegisterPost("task", taskHandler{}) }

type TaskData struct {
	Typename  string      `json:"__typename"`
	DueAt     *time.Time  `json:"dueAt"`
	Done      bool        `json:"done"`
	Assignees []uuid.UUID `json:"assignees"`
}

func (taskHandler) Resolve(_ context.Context, n Node) (json.RawMessage, error) {
	var input struct {
		TaskData
		CanReadUsers bool  `json:"taskCanReadUsers"`
		Done         *bool `json:"done"`
	}
	if err := json.Unmarshal(n.Data, &input); err != nil || input.Done == nil {
		return nil, fmt.Errorf("task %s: %w", n.ID, domain.ErrInvalid)
	}
	if !input.CanReadUsers {
		input.Assignees = nil
	} else if input.Assignees == nil {
		input.Assignees = []uuid.UUID{}
	}
	input.TaskData.Done = *input.Done
	input.Typename = "TaskContent"
	return json.Marshal(input.TaskData)
}
