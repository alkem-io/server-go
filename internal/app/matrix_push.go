package app

// The call signals the unread counts read: a legacy invite, and the two MatrixRTC ring signals.
const (
	MatrixCallInvite      = "m.call.invite"
	MatrixCallNotify      = "org.matrix.msc4075.call.notify"
	MatrixRTCNotification = "org.matrix.msc4075.rtc.notification"
)

var MatrixCallTypes = []string{MatrixCallInvite, MatrixCallNotify, MatrixRTCNotification}

// MatrixRings is whether a MatrixRTC call signal rings.
func MatrixRings(callType, notifyType, notificationType string) bool {
	return callType == MatrixCallNotify && notifyType == "ring" || callType == MatrixRTCNotification && notificationType == "ring"
}

// MatrixPushCounts is what a pusher's gateway is told of its owner: the rooms with unread notifications and the unread
// rings.
type MatrixPushCounts struct {
	Unread      int64 `json:"unread"`
	MissedCalls int64 `json:"missed_calls"`
}
