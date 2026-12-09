package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type readMarkerFixture func(context.Context, []uuid.UUID, *string, bool) (map[uuid.UUID][]app.SyncStateRecord, error)

func (f readMarkerFixture) ReadMatrixRoomMarkers(ctx context.Context, rooms []uuid.UUID, since *string, fullyReadOnly bool) (map[uuid.UUID][]app.SyncStateRecord, error) {
	return f(ctx, rooms, since, fullyReadOnly)
}

func TestFullyReadAccountDataUsesTheVerifiedPathOwner(t *testing.T) {
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	room, event := uuid.New(), uuid.New()
	stateKey := "m.fully_read"

	for _, test := range []struct {
		name, room, code string
		actor            uuid.UUID
		status           int
		record           bool
		err              error
	}{
		{name: "own marker", room: ids.Room(room), actor: session.ActorID, status: http.StatusOK, record: true},
		{name: "another path owner", room: ids.Room(room), actor: uuid.New(), status: http.StatusForbidden, code: "M_FORBIDDEN"},
		{name: "bad room", room: "!malformed:fixture.test", actor: session.ActorID, status: http.StatusBadRequest, code: "M_INVALID_PARAM"},
		{name: "no readable marker", room: ids.Room(room), actor: session.ActorID, status: http.StatusNotFound, code: "M_NOT_FOUND"},
		{name: "database unavailable", room: ids.Room(room), actor: session.ActorID, status: http.StatusInternalServerError, code: "M_UNKNOWN", err: errors.New("repository unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			reader := readMarkerFixture(func(ctx context.Context, rooms []uuid.UUID, since *string, only bool) (map[uuid.UUID][]app.SyncStateRecord, error) {
				calls++
				require.Equal(t, session.ActorID, app.VerdictActor(ctx))
				require.Equal(t, []uuid.UUID{room}, rooms)
				require.Nil(t, since, "the account-data route reads the current marker")
				require.True(t, only, "ordinary public and private receipts are never returned here")
				if test.record {
					return map[uuid.UUID][]app.SyncStateRecord{
						room: {{Kind: "fully_read", StateKey: &stateKey, RelationID: &event}},
					}, nil
				}
				return nil, test.err
			})
			routes := &SyncRoutes{Logger: zap.NewNop(), Envelopes: Envelopes{IDs: ids}}
			r := chi.NewRouter()
			Mount(r, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.RoomReadMarkerRoutes(reader)})
			path := "/_matrix/client/v3/user/" + url.PathEscape(ids.User(test.actor)) +
				"/rooms/" + url.PathEscape(test.room) + "/account_data/m.fully_read"
			out := httptest.NewRecorder()
			r.ServeHTTP(out, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, test.status, out.Code, out.Body.String())
			var response map[string]string
			require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response))
			if test.record {
				require.Equal(t, map[string]string{"event_id": Event(event)}, response)
			} else {
				require.Equal(t, test.code, response["errcode"])
			}
			if test.status == http.StatusForbidden || test.status == http.StatusBadRequest {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}
