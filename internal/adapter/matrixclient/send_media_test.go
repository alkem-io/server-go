package matrixclient

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestSendMediaParsesCanonicalLocatorAndCarriesAssertions(t *testing.T) {
	room, locator := uuid.New(), uuid.New()
	h, _, messages, router := sendRouter()
	for _, msgType := range []string{"m.image", "m.file"} {
		body := fmt.Sprintf(`{"msgtype":%q,"body":"image.png","url":%q,"info":{"mimetype":"image/png","size":7,"w":64,"h":32}}`, msgType, h.IDs.Media(locator))
		w := putMessage(router, h.IDs.Room(room)+"/send/m.room.message/media", body)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		in, ok := messages.inputs[len(messages.inputs)-1].(app.SendMessageInput)
		require.True(t, ok)
		require.Equal(t, room, in.RoomID)
		require.Equal(t, "image.png", in.Body)
		require.NotNil(t, in.Attachment)
		require.Equal(t, locator, in.Attachment.LocatorID)
		require.Equal(t, h.IDs.Media(locator), in.Attachment.ContentURI(locator))
		require.Equal(t, "image/png", *in.Attachment.Info.MIME)
		require.EqualValues(t, 7, *in.Attachment.Info.Size)
		require.Equal(t, 64, *in.Attachment.Info.Width)
		require.Equal(t, 32, *in.Attachment.Info.Height)
	}
	noInfo := fmt.Sprintf(`{"msgtype":"m.file","body":"file","url":%q}`, h.IDs.Media(locator))
	w := putMessage(router, h.IDs.Room(room)+"/send/m.room.message/without-info", noInfo)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	in := messages.inputs[len(messages.inputs)-1].(app.SendMessageInput)
	require.Equal(t, app.MessageMediaAssertions{}, in.Attachment.Info)
}

func TestSendMediaRefusesUnknownOrMalformedClaimsBeforeTheWriter(t *testing.T) {
	room, locator := uuid.New(), uuid.New()
	h, _, messages, router := sendRouter()
	for _, body := range []string{
		`{"msgtype":"m.image","body":"image","url":"mxc://foreign.test/` + locator.String() + `"}`,
		`{"msgtype":"m.image","body":"image","url":"mxc://example.test/not-an-id"}`,
		`{"msgtype":"m.image","body":"image","url":null}`,
		`{"msgtype":"m.image","body":"image","url":7}`,
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"m.relates_to":{"rel_type":"m.replace","event_id":"$%s"}}`, h.IDs.Media(locator), uuid.New()),
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"m.mentions":{"user_ids":["@foreign:elsewhere"]}}`, h.IDs.Media(locator)),
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"info":{"size":null}}`, h.IDs.Media(locator)),
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"info":{"size":-1}}`, h.IDs.Media(locator)),
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"info":{"w":0}}`, h.IDs.Media(locator)),
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"format":""}`, h.IDs.Media(locator)),
		fmt.Sprintf(`{"msgtype":"m.image","body":"image","url":%q,"info":{"unexpected":1}}`, h.IDs.Media(locator)),
	} {
		w := putMessage(router, h.IDs.Room(room)+"/send/m.room.message/invalid", body)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	}
	require.Empty(t, messages.inputs)
}
