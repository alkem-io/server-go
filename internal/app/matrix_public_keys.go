package app

import (
	"encoding/json"

	"github.com/google/uuid"
)

type MatrixDevicePublicKey struct {
	Actor  uuid.UUID
	Device string
	Value  json.RawMessage
}
