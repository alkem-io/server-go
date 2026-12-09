package matrixclient

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestSendPreservesThreadRootRichReplyAndFallback(t *testing.T) {
	room, root, target := uuid.New(), uuid.New(), uuid.New()
	thread := fmt.Sprintf(`"rel_type":"m.thread","event_id":%q`, Event(root))
	reply := fmt.Sprintf(`"m.in_reply_to":{"event_id":%q}`, Event(target))
	yes, no := true, false
	h, _, writer, router := sendRouter()
	for _, content := range []struct{ name, fields string }{
		{"text", `"msgtype":"m.text","body":"reply"`},
		{"media", fmt.Sprintf(`"msgtype":"m.image","body":"image.png","url":%q`, h.IDs.Media(uuid.New()))},
	} {
		for _, tc := range []struct {
			name, relation string
			root, target   *uuid.UUID
			fallingBack    *bool
		}{
			{"rich reply", reply, nil, &target, nil},
			{"bare thread", thread, &root, nil, nil},
			{"bare thread with flag", thread + `,"is_falling_back":true`, &root, nil, &yes},
			{"thread reply with true flag", thread + "," + reply + `,"is_falling_back":true`, &root, &target, &yes},
			{"thread reply with false flag", thread + "," + reply + `,"is_falling_back":false`, &root, &target, &no},
			{"thread reply without flag", thread + "," + reply, &root, &target, nil},
		} {
			t.Run(content.name+"/"+tc.name, func(t *testing.T) {
				writer.inputs, writer.err = nil, nil
				body := fmt.Sprintf(`{%s,"m.relates_to":{%s}}`, content.fields, tc.relation)
				path := h.IDs.Room(room) + "/send/m.room.message/thread-txn"
				w := putMessage(router, path, body)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Len(t, writer.inputs, 1)
				in := writer.inputs[0].(app.SendMessageInput)
				assert.Equal(t, room, in.RoomID)
				assert.Equal(t, tc.root, in.ThreadRoot)
				assert.Equal(t, tc.target, in.ReplyTo)
				assert.Equal(t, tc.fallingBack, in.FallingBack)
				assert.Equal(t, "thread-txn", in.TransactionID)
				writer.err = domain.ErrInvalid
				w = putMessage(router, path, body)
				assert.Equal(t, http.StatusBadRequest, w.Code, "the writer's target/scope refusal propagates")
				assert.Contains(t, w.Body.String(), "M_INVALID_PARAM")
			})
		}
	}
}

func TestSendRejectsMalformedMessageRelations(t *testing.T) {
	root, target := Event(uuid.New()), Event(uuid.New())
	for _, relation := range []string{
		`{"rel_type":"m.thread","event_id":"$bad"}`,
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"is_falling_back":true,"m.in_reply_to":{"event_id":"$bad"}}`, root),
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":"$bad","m.in_reply_to":{"event_id":%q}}`, target),
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"key":"unexpected"}`, root),
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"is_falling_back":null}`, root),
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"is_falling_back":"true"}`, root),
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"m.in_reply_to":null}`, root),
		fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"m.in_reply_to":{"extra":true}}`, root),
		fmt.Sprintf(`{"m.in_reply_to":{"event_id":%q},"is_falling_back":false}`, target),
		`{"is_falling_back":true}`,
		`{"rel_type":"m.thread"}`,
	} {
		t.Run(relation, func(t *testing.T) {
			h, _, writer, router := sendRouter()
			w := putMessage(router, h.IDs.Room(uuid.New())+"/send/m.room.message/txn", `{"msgtype":"m.text","body":"reply","m.relates_to":`+relation+`}`)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Empty(t, writer.inputs)
		})
	}
}
