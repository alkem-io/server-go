package matrixclient

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestRoomThreadsAnswersAnEmptyListOnlyAfterTheRoomRead(t *testing.T) {
	room := uuid.New()
	signedIn := Session{ActorID: uuid.New(), DeviceID: "DEV", Authority: app.MessageAuthorityBearer}
	sync := &fakeClassic{}
	routes, h := syncServer(t, sync, signedIn)
	path := "/_matrix/client/v1/rooms/" + routes.IDs.Room(room) + "/threads"
	code, body := call(t, h, path+"?include=participated&limit=30&dir=b")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, map[string]any{"chunk": []any{}}, body, "an empty room has no continuation")
	require.Equal(t, app.ConversationThreadRead{Room: room, Participated: true, Limit: 30}, sync.gotThreads)
	sync.threads = app.ConversationEventPage{Next: 42}
	code, body = call(t, h, path)
	require.Equal(t, http.StatusOK, code)
	token := body["next_batch"].(string)
	sync.threads = app.ConversationEventPage{}
	code, body = call(t, h, path+"?from="+url.QueryEscape(token))
	require.Equal(t, http.StatusOK, code)
	require.NotNil(t, sync.gotThreads.Before)
	require.Equal(t, int64(42), *sync.gotThreads.Before)
	require.Equal(t, 5, sync.gotThreads.Limit)
	require.NotContains(t, body, "next_batch")
	code, body = call(t, h, path+"?include=participated&from="+url.QueryEscape(token))
	require.Equal(t, http.StatusBadRequest, code, body)
	for _, query := range []string{"?include=everything", "?limit=-1", "?limit=x", "?from=t1"} {
		code, body = call(t, h, path+query)
		require.Equal(t, http.StatusBadRequest, code, query)
		require.Equal(t, "M_INVALID_PARAM", body["errcode"], query)
	}
	sync.threadsErr = domain.ErrForbidden
	code, body = call(t, h, path)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, "M_FORBIDDEN", body["errcode"])
	sync.threadsErr = domain.ErrNotFound
	code, body = call(t, h, path)
	require.Equal(t, http.StatusNotFound, code, "an absent room is not found, not refused")
	require.Equal(t, "M_NOT_FOUND", body["errcode"])
	code, body = call(t, h, "/_matrix/client/v1/rooms/!not-a-room:test/threads")
	require.Equal(t, http.StatusNotFound, code, "an unparseable room id names no room")
	require.Equal(t, "M_NOT_FOUND", body["errcode"])
	sync.threadsErr = errors.New("projection unavailable")
	code, _ = call(t, h, path)
	require.Equal(t, http.StatusInternalServerError, code)

	_, anonymous := syncServer(t, &fakeClassic{threadsErr: domain.ErrForbidden}, Session{ActorID: entity.AnonymousActorID})
	code, body = call(t, anonymous, path)
	require.Equal(t, http.StatusNotFound, code, "a signed-out peek cannot tell an unreadable room from an absent one")
	require.Equal(t, "M_NOT_FOUND", body["errcode"])
}
