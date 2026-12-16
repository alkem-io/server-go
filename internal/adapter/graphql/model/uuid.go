package model

import (
	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

func MarshalUUID(id uuid.UUID) graphql.Marshaler {
	return graphql.MarshalString(id.String())
}

// UnmarshalUUID refuses a malformed id as invalid input, as legacy did (scalar.uuid.ts:28-37).
func UnmarshalUUID(value any) (uuid.UUID, error) {
	id, err := graphql.UnmarshalUUID(value)
	if err != nil {
		return uuid.Nil, domain.ErrInvalid
	}
	return id, nil
}
