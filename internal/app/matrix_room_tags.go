package app

const MatrixMutedTag = "io.alkemio.muted"

// MatrixMentionsOnlyTag is the private tag Matrix's per-room "Mentions and keywords only" rule is stored as: only messages
// that mention the reader (and rings) notify in that room (#375). A mute wins over it.
const MatrixMentionsOnlyTag = "io.alkemio.mentions_only"

// MatrixAllMessagesTag is the private tag Matrix's per-room "All messages" rule is stored as: a room rule that notifies,
// so every message there notifies whatever the account's rules say (Element X writes it under a mentions-only default,
// seed 2026-12-29, #450). A room has one room rule: setting either form clears the other. A mute wins over both.
const MatrixAllMessagesTag = "io.alkemio.all_messages"

// MatrixNotificationTags are the private tags a room's notification level is stored as: the mute and either room rule.
// Clients set and see them only as their push rules; the tag route neither shows nor takes them (#375, #453).
var MatrixNotificationTags = []string{MatrixMutedTag, MatrixMentionsOnlyTag, MatrixAllMessagesTag}

// MatrixRoomTag is a private Matrix tag's optional position within that tag. Quiet keeps an "All messages" room rule
// written without the default sound, `["notify"]` alone, as it was written; only the room-rule route sets it (#450).
type MatrixRoomTag struct {
	Order *float64 `json:"order,omitempty"`
	Quiet bool     `json:"quiet,omitempty"`
}
