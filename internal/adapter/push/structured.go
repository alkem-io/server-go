package push

import (
	"strconv"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

// structured is a messenger app's keys (035 contracts/push.md §3), event_id_only as the messenger's contract has it
// (messaging-app, seed 2026-12-29): the push's type and purpose and the Matrix ids of its room, message and a ring's
// caller, never a name or text; the app fetches those through the Matrix API.
func structured(ids matrixclient.MatrixIDs, message app.PushMessage) map[string]string {
	keys := map[string]string{"purpose": message.Purpose, "type": "activity"}
	if message.Room != nil {
		keys["type"], keys["room_id"] = "message", ids.Room(*message.Room)
	}
	if message.Event != nil {
		keys["event_id"] = matrixclient.Event(*message.Event)
	}
	if message.Caller != nil {
		keys["type"], keys["sender_id"], keys["has_video"] = "call", ids.User(*message.Caller), strconv.FormatBool(message.Video)
	}
	return keys
}

// expiresAt is a ring's expiry in whole seconds, rounded up.
func expiresAt(ms int64) int64 { return (ms + 999) / 1000 }
