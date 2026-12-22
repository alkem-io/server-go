package app

const MatrixMutedTag = "io.alkemio.muted"

// MatrixRoomTag is a private Matrix tag's optional position within that tag.
type MatrixRoomTag struct {
	Order *float64 `json:"order,omitempty"`
}
