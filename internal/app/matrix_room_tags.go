package app

const MatrixMutedTag = "io.alkemio.muted"

// MatrixMentionsOnlyTag is the private tag Matrix's per-room "Mentions and keywords only" rule is stored as: only messages
// that mention the reader (and rings) notify in that room (#375). A mute wins over it.
const MatrixMentionsOnlyTag = "io.alkemio.mentions_only"

// MatrixRoomTag is a private Matrix tag's optional position within that tag.
type MatrixRoomTag struct {
	Order *float64 `json:"order,omitempty"`
}
