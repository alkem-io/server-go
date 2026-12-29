package push

import (
	"strconv"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

// structured is a configured push app's keys (035 contracts/push.md §3): the purpose and the Matrix ids of the room, the
// message and a ringing call's caller, so the app opens or fetches the conversation through the Matrix API.
func structured(ids matrixclient.MatrixIDs, message app.PushMessage) map[string]string {
	keys := map[string]string{"purpose": message.Purpose}
	if message.Room != nil {
		keys["room_id"] = ids.Room(*message.Room)
	}
	if message.Event != nil {
		keys["event_id"] = matrixclient.Event(*message.Event)
	}
	if message.Caller != nil {
		keys["type"], keys["sender_id"], keys["sender_name"] = "call", ids.User(*message.Caller), message.CallerName
		keys["has_video"] = strconv.FormatBool(message.Video)
	}
	return keys
}
