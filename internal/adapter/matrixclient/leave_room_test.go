package matrixclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type conversationLeaveFunc func(context.Context, uuid.UUID) error

func (f conversationLeaveFunc) LeaveNativeConversation(ctx context.Context, room uuid.UUID) error {
	return f(ctx, room)
}

func TestLeaveRoomUsesVerifiedActorAndCanonicalRoom(t *testing.T) {
	identity := livePlatformResolution()
	resolver := &platformResolverWitness{}
	auth := &SessionAuth{Resolver: resolver, Devices: &platformDevicesWitness{}, Logger: zap.NewNop()}
	ids := MatrixIDs{Server: "example.test"}
	room, projected := uuid.New(), uuid.New()
	var calls int
	membership := &app.NativeConversationLeaveService{Repository: conversationLeaveFunc(func(ctx context.Context, id uuid.UUID) error {
		calls++
		require.Equal(t, identity.Actor.Effective, app.ActorFrom(ctx).Effective)
		if id == projected {
			return domain.ErrForbidden
		}
		require.Equal(t, room, id)
		return nil
	})}
	handler := &LeaveRoomHandler{
		Conversations: membership, IDs: ids, Logger: auth.Logger, MaxRequestBytes: 64,
	}
	router := chi.NewRouter()
	gateway, err := NewGateway(auth, nil, "https://platform.example.test")
	require.NoError(t, err)
	Mount(router, RouteGroup{Authenticate: func(next http.Handler) http.Handler {
		return gateway.Admit(next, false)
	}, Routes: handler.Routes})
	instance := uuid.NewString()
	for _, tc := range []struct {
		name, roomID, body, code string
		auth                     bool
		status, queries          int
	}{
		{"anonymous", ids.Room(room), `{}`, "M_UNKNOWN_TOKEN", false, http.StatusUnauthorized, 0},
		{"foreign", "!not-local:foreign.test", `{}`, "M_INVALID_PARAM", true, http.StatusBadRequest, 0},
		{"other-actor", ids.Room(room), `{"user_id":"@other:example.test"}`, "M_BAD_JSON", true, http.StatusBadRequest, 0},
		{"malformed", ids.Room(room), `{"reason":null}`, "M_BAD_JSON", true, http.StatusBadRequest, 0},
		{"oversized", ids.Room(room), strings.Repeat(" ", 65), "M_TOO_LARGE", true, http.StatusRequestEntityTooLarge, 0},
		{"leave", ids.Room(room), `{}`, "", true, http.StatusOK, 1},
		{"projected", ids.Room(projected), `{"reason":"leave"}`, "M_FORBIDDEN", true, http.StatusForbidden, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			path := fmt.Sprintf("/_matrix/client/v3/rooms/%s/leave", tc.roomID)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
			req.Header.Set("X-Alkemio-Client", "web")
			req.Header.Set("X-Alkemio-Client-Instance", instance)
			resolver.result = app.SessionResolution{State: app.SessionAbsent}
			if tc.auth {
				resolver.result = identity
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Equal(t, tc.queries, calls-before)
			if tc.code == "" {
				require.JSONEq(t, `{}`, w.Body.String())
			} else {
				require.Contains(t, w.Body.String(), tc.code)
			}
		})
	}
}
