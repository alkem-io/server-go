package app

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	MatrixCallMember = "org.matrix.msc3401.call.member"
)

type CallEvent struct {
	Room     uuid.UUID
	Type     string
	StateKey *string
	Content  json.RawMessage
	Txn      string
}

func IsMatrixCallSignal(eventType string) bool {
	switch eventType {
	case "m.call.invite", "m.call.answer", "m.call.candidates", "m.call.hangup", "m.call.reject", "m.call.select_answer",
		"m.call.negotiate", "m.call.sdp_stream_metadata_changed", "org.matrix.msc4075.call.notify",
		"org.matrix.msc4075.rtc.notification", "org.matrix.msc4310.rtc.decline", "org.matrix.msc4143.rtc.member",
		"io.element.call.encryption_keys", "io.element.call.reaction":
		return true
	default:
		return false
	}
}

// RTCRings reports whether a MatrixRTC call signal rings the room: an MSC4075 call notify or RTC notification whose
// type is ring (the MSC4075 ring push rules). Sync counts it as Synapse does, and it is what rings a native device (#265).
func RTCRings(eventType, notifyType, notificationType string) bool {
	return eventType == "org.matrix.msc4075.call.notify" && notifyType == "ring" ||
		eventType == "org.matrix.msc4075.rtc.notification" && notificationType == "ring"
}

type CallSignal struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
}

type DelayedCallLeave struct {
	Room     uuid.UUID `json:"room"`
	StateKey string    `json:"state_key"`
	Device   string    `json:"device"`
	Delay    int64     `json:"delay_ms"`
	Due      int64     `json:"expires_at_unix"`
	Txn      string    `json:"-"`
}

func (p *DelayedCallLeave) Restart() {
	p.Due = time.Now().Add(time.Duration(p.Delay)*time.Millisecond + time.Second - 1).Unix()
}
