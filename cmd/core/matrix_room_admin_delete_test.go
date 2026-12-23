package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// A room admin removes another participant's message only in a group room; the two administering parties of a direct
// room each remove only their own.
func TestMatrixRoomAdminRemovesOthersMessagesOnlyInGroupRooms(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	admin, adminSub := convOtherActor(t, pool, "room-admin-"+uuid.NewString()[:8], "Room admin")
	other, otherSub := convOtherActor(t, pool, "room-other-"+uuid.NewString()[:8], "Room other")
	stack := newMatrixMediaStack(t, pool, matrixMediaStackPrincipals{
		"admin": {Subject: adminSub, RequesterID: admin, EffectiveID: admin, DeviceID: "ADMIN"},
		"other": {Subject: otherSub, RequesterID: other, EffectiveID: other, DeviceID: "OTHER"},
	})
	administer := func(room uuid.UUID, actors ...uuid.UUID) {
		_, err := pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
		 SELECT actor,$2,'admin','user','room' FROM unnest($1::uuid[]) actor`, actors, room)
		require.NoError(t, err)
	}
	put := func(room uuid.UUID, token, route, body string, status int) string {
		t.Helper()
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + route
		var event struct {
			EventID string `json:"event_id"`
		}
		require.NoError(t, json.Unmarshal(stack.call(t, stack.core, http.MethodPut, path, token, "application/json", []byte(body), status), &event))
		return event.EventID
	}
	redact := func(room uuid.UUID, token, event, txn string, status int) {
		t.Helper()
		put(room, token, "/redact/"+url.PathEscape(event)+"/"+txn, `{}`, status)
	}

	direct := convRoom(t, pool, admin, other, true)
	administer(direct, admin, other) // as conversation creation leaves a direct room
	theirs := put(direct, "other", "/send/m.room.message/d1", `{"msgtype":"m.text","body":"theirs"}`, http.StatusOK)
	redact(direct, "admin", theirs, "d-refused", http.StatusForbidden)
	mine := put(direct, "admin", "/send/m.room.message/d2", `{"msgtype":"m.text","body":"mine"}`, http.StatusOK)
	redact(direct, "admin", mine, "d-own", http.StatusOK)

	group := convRoom(t, pool, admin, other, false)
	administer(group, admin) // the creator administers a group room
	theirs = put(group, "other", "/send/m.room.message/g1", `{"msgtype":"m.text","body":"theirs"}`, http.StatusOK)
	redact(group, "admin", theirs, "g-moderated", http.StatusOK)
	mine = put(group, "admin", "/send/m.room.message/g2", `{"msgtype":"m.text","body":"mine"}`, http.StatusOK)
	redact(group, "other", mine, "g-refused", http.StatusForbidden)
}
