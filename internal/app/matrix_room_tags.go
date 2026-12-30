package app

import "encoding/json"

const MatrixMutedTag = "io.alkemio.muted"

// MatrixRoomRuleTag keeps the reader's Matrix room push rule for the room, its actions as written (#375).
const MatrixRoomRuleTag = "io.alkemio.room_rule"

// InternalRoomTagPrefix marks the tags Core keeps for itself: never on the wire, never written by a client (#453).
const InternalRoomTagPrefix = "io.alkemio."

// MatrixRoomTag is a private Matrix tag's optional position within that tag.
type MatrixRoomTag struct {
	Order   *float64        `json:"order,omitempty"`
	Actions json.RawMessage `json:"actions,omitempty"` // a room rule's
}
