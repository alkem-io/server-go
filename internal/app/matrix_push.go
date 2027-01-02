package app

// MatrixPushCounts is what a pusher's gateway is told of its owner: the rooms with unread notifications and the unread
// rings.
type MatrixPushCounts struct {
	Unread      int64 `json:"unread"`
	MissedCalls int64 `json:"missed_calls"`
}
