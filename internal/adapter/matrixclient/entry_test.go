package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func platformEntryContext() (context.Context, Session) {
	session := Session{ActorID: uuid.New(), DeviceID: uuid.NewString(), Authority: app.MessageAuthorityPlatformSession}
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: uuid.New(), Effective: session.ActorID})
	ctx = app.WithMessageIdentity(ctx, app.MessageIdentity{DeviceID: session.DeviceID, Transport: app.MessageTransportMatrix,
		Authority: app.MessageAuthorityPlatformSession})
	return WithSession(ctx, session), session
}

func entryMiddleware(ctx context.Context) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bound := app.WithActor(r.Context(), app.ActorFrom(ctx))
			identity, _ := app.MessageIdentityFrom(ctx)
			bound = app.WithMessageIdentity(bound, identity)
			session, _ := SessionFrom(ctx)
			next.ServeHTTP(w, r.WithContext(WithSession(bound, session)))
		})
	}
}

func TestPlatformEntryUsesTheSameWriteAndWhoamiHandlersWithoutBearerCredentials(t *testing.T) {
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "example.test"}
	id := uuid.New()
	writes := &sendMessages{result: app.MessageWriteResult{RecordID: &id, Outcome: app.MessageInserted}}
	state := &stateWriter{}
	send := &SendHandler{Messages: writes, IDs: ids, MaxRequestBytes: 1 << 20}
	controls := &StateHandler{Messages: state, IDs: ids, MaxRequestBytes: 1 << 20,
		ReceiptKinds: map[string]uuid.UUID{"m.read": uuid.New()}}
	router := chi.NewRouter()
	router.Route("/api/matrix", func(r chi.Router) {
		Mount(r, RouteGroup{Authenticate: entryMiddleware(ctx),
			Routes: func(r chi.Router) {
				send.ConversationMessageRoutes(r)
				controls.ReadMarkerRoutes(r)
				(CallProtocol{}).clientRoutes(ids)(r)
			}})
	})
	room := ids.Room(uuid.New())
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, "/rooms/" + room + "/send/m.room.message/txn", `{"msgtype":"m.text","body":"hello"}`},
		{http.MethodPost, "/rooms/" + room + "/receipt/m.read/" + Event(id), `{}`},
		{http.MethodGet, "/account/whoami", ""},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(tc.method, "/api/matrix/_matrix/client/v3"+tc.path, strings.NewReader(tc.body)))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		if tc.method == http.MethodGet {
			var body map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, map[string]string{"user_id": ids.User(session.ActorID), "device_id": session.DeviceID}, body)
		}
	}
	require.Len(t, writes.inputs, 1)
	require.Len(t, state.batches, 1)
	assert.Equal(t, app.MessageAuthorityPlatformSession, writes.id.Authority)
	assert.Nil(t, writes.id.GrantRef)
	assert.Equal(t, writes.id, state.id)
	assert.Equal(t, app.ActorFrom(ctx), writes.actor)
}
