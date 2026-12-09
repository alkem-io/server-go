package app

import "github.com/google/uuid"

type VerifiedOperation struct {
	Operation string    `json:"operation"`
	Resource  uuid.UUID `json:"resource"`
}
