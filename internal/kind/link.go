package kind

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/alkem-io/server-go/internal/domain"
)

type linkHandler struct{ Default }

// cta posts carry a link content the same way (handlers are registered under each kind).
func init() {
	RegisterPost("link", linkHandler{})
	RegisterPost("cta", linkHandler{})
}

func (linkHandler) Resolve(_ context.Context, n Node) (json.RawMessage, error) {
	var input struct {
		Config *struct {
			Role string `json:"role"`
			Min  int    `json:"min"`
			Max  int    `json:"max"`
		} `json:"linkContent"`
		Links []json.RawMessage `json:"contentLinks"`
	}
	if err := json.Unmarshal(n.Data, &input); err != nil || input.Config == nil {
		return nil, fmt.Errorf("link content %s: missing declaration: %w", n.ID, domain.ErrInvalid)
	}
	config := input.Config
	if config.Role == "" || config.Min != 1 || config.Max != 1 {
		return nil, fmt.Errorf("link content %s: invalid declaration: %w", n.ID, domain.ErrInvalid)
	}
	var matches []json.RawMessage
	for _, row := range input.Links {
		var link struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(row, &link); err != nil {
			return nil, fmt.Errorf("link content %s: invalid row: %w", n.ID, domain.ErrInvalid)
		}
		if link.Role == config.Role {
			matches = append(matches, row)
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("link content %s: expected one %s row, got %d: %w", n.ID, config.Role, len(matches), domain.ErrInvalid)
	}
	return json.Marshal(struct {
		Typename string          `json:"__typename"`
		Link     json.RawMessage `json:"link"`
	}{"LinkContent", matches[0]})
}
