package kratos

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

func (c *Client) SetIdentityActive(ctx context.Context, id uuid.UUID, active bool) error {
	state := "inactive"
	if active {
		state = "active"
	}
	var change [1]struct {
		Operation string `json:"op"`
		Path      string `json:"path"`
		Value     string `json:"value"`
	}
	change[0].Operation, change[0].Path, change[0].Value = "replace", "/state", state
	payload, _ := json.Marshal(change) // The command fields are all strings.
	raw, _, err := c.admin(ctx, http.MethodPatch, "/"+id.String(), payload)
	if err != nil {
		return err
	}
	var result struct {
		ID    uuid.UUID `json:"id"`
		State string    `json:"state"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("kratos identity state response: %w", err)
	}
	if result.ID != id || result.State != state {
		return fmt.Errorf("kratos identity state was not confirmed: %w", domain.ErrConflict)
	}
	return nil
}
