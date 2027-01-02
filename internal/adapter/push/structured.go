package push

import (
	"strconv"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

// structured is a messenger app's keys (035 contracts/push.md §3), as the messenger's contract has them (messaging-app,
// 2026-12-29 and 2026-12-30): the push's type and purpose, the Matrix ids of a message's room and event and of a ring's
// caller, and an activity push's inbox row, never a name or text. The app fetches a message or ring through the Matrix
// API and an activity notice through GraphQL node(id) with that row's id.
func structured(ids matrixclient.MatrixIDs, message app.PushMessage) map[string]string {
	keys := map[string]string{"purpose": message.Purpose, "type": message.Type()}
	if message.Room != nil {
		keys["room_id"] = ids.Room(*message.Room)
	}
	if message.Event != nil {
		keys["event_id"] = matrixclient.Event(*message.Event)
	}
	if message.Notification != nil {
		keys["notification_id"] = message.Notification.String()
	}
	if message.Caller != nil {
		keys["sender_id"], keys["has_video"] = ids.User(*message.Caller), strconv.FormatBool(message.Video)
	}
	return keys
}

// expiresAt is a ring's expiry in whole seconds, rounded up.
func expiresAt(ms int64) int64 { return (ms + 999) / 1000 }
