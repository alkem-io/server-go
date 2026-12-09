package app

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

func (r ConsentRule) ActAs(scopes []string) (*uuid.UUID, error) {
	if r.ActAsPrefix == "" {
		return nil, nil
	}
	var selected *uuid.UUID
	for _, scope := range scopes {
		if !strings.HasPrefix(scope, r.ActAsPrefix) {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("multiple acting-identity scopes: %w", domain.ErrInvalid)
		}
		id, err := uuid.Parse(strings.TrimPrefix(scope, r.ActAsPrefix))
		if err != nil || id == uuid.Nil {
			return nil, fmt.Errorf("invalid acting-identity scope: %w", domain.ErrInvalid)
		}
		selected = &id
	}
	return selected, nil
}
