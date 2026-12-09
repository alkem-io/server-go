package resolver

import "github.com/alkem-io/server-go/internal/domain"

func inputObject(value any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, domain.ErrInvalid
	}
	return object, nil
}
