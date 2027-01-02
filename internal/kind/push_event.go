package kind

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// The call signals the unread counts read: a legacy invite, and the MatrixRTC ring signal in both its spellings. The
// ring rules test both spellings as RingEventType.
const (
	MatrixCallInvite = "m.call.invite"
	MatrixCallNotify = "org.matrix.msc4075.call.notify"
	RingEventType    = "org.matrix.msc4075.rtc.notification"
)

var MatrixCallTypes = []string{MatrixCallInvite, MatrixCallNotify, RingEventType}

// CallRing is what a call signal says of its ring (MSC4075): whether it rings, its video intent (a native app rings a
// video call as one) and, when it states when it was sent and how long it rings, its end (unix ms).
type CallRing struct {
	Rings, Video bool
	Expires      *int64
}

// DecodeCallRing reads a call signal's content, the same for the ring's fact at the write and for the unread counts.
func DecodeCallRing(callType string, content json.RawMessage) CallRing {
	var ring struct {
		NotifyType       string `json:"notify_type"`
		NotificationType string `json:"notification_type"`
		Intent           string `json:"m.call.intent"`
		SentAt           int64  `json:"sender_ts"`
		Lifetime         int64  `json:"lifetime"`
	}
	if json.Unmarshal(content, &ring) != nil {
		return CallRing{}
	}
	decoded := CallRing{Video: ring.Intent == "video",
		Rings: callType == MatrixCallNotify && ring.NotifyType == "ring" || callType == RingEventType && ring.NotificationType == "ring"}
	if ring.SentAt > 0 && ring.Lifetime > 0 {
		decoded.Expires = new(ring.SentAt + ring.Lifetime)
	}
	return decoded
}

// StoredEvent is one stored native timeline row as the push rules read it (#375): the intake of a new event and the
// unread counts decode the row the same way, from its kind and its content as stored. An edit is judged by its own
// content: its notice flag, body and top-level m.mentions, absent m.mentions apart from empty ones. The reader's facts (MentionsMe, OneToOne, SenderNotifies)
// are set per reader.
type StoredEvent struct {
	PushEvent
	Mentioned []uuid.UUID // m.mentions.user_ids, as actors
	Ring      CallRing
}

// storedTypes is the Matrix event type of each native row kind the rules read.
var storedTypes = map[string]string{"text": "m.room.message", "media": "m.room.message", "replace": "m.room.message",
	"member": "m.room.member", "reaction": "m.reaction"}

// DecodeStoredEvent decodes a stored row; a row that does not decode is an error, never an event without content.
func DecodeStoredEvent(kindName string, payload []byte) (StoredEvent, error) {
	var content struct {
		Body     string `json:"body"`
		TextType string `json:"text_type"`
		Mentions *struct {
			Actors []uuid.UUID `json:"actors"`
			Room   bool        `json:"room"`
		} `json:"mentions"`
		Type    string          `json:"type"` // a call signal's
		Content json.RawMessage `json:"content"`
	}
	if len(payload) > 0 && json.Unmarshal(payload, &content) != nil {
		return StoredEvent{}, fmt.Errorf("stored %s event: invalid content", kindName)
	}
	event := StoredEvent{PushEvent: PushEvent{Type: storedTypes[kindName], Notice: content.TextType == "notice",
		Edit: kindName == "replace", Body: content.Body, HasMentions: content.Mentions != nil}}
	if content.Mentions != nil {
		event.Mentioned, event.RoomMention = content.Mentions.Actors, content.Mentions.Room
	}
	if kindName == "call_notify" {
		event.Type, event.Ring = content.Type, DecodeCallRing(content.Type, content.Content)
	}
	return event, nil
}
