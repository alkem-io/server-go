package model

import (
	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
)

func MarshalUUID(id uuid.UUID) graphql.Marshaler {
	return graphql.MarshalString(id.String())
}

func UnmarshalUUID(value any) (uuid.UUID, error) {
	return graphql.UnmarshalUUID(value)
}
