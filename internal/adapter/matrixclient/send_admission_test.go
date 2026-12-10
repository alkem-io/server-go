package matrixclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestEveryWriteRouteRequiresTheVerifiedTransportContext(t *testing.T) {
	a, p := newAuthFixture()
	verified, err := a.authenticate(context.Background(), "secret")
	require.NoError(t, err)
	ids := MatrixIDs{Server: "example.test"}
	room, target := ids.Room(uuid.New()), Event(uuid.New())
	for _, tc := range []struct {
		name   string
		change func(context.Context) context.Context
	}{
		{"missing context", func(context.Context) context.Context { return context.Background() }},
		{"missing requester", func(ctx context.Context) context.Context {
			return app.WithActor(ctx, app.ActorContext{Effective: p.principal.EffectiveID})
		}},
		{"another actor", func(ctx context.Context) context.Context {
			return app.WithActor(ctx, app.ActorContext{Requester: p.principal.EffectiveID, Effective: uuid.New()})
		}},
		{"unbound authority", func(ctx context.Context) context.Context {
			session, _ := SessionFrom(ctx)
			session.Authority = 0
			return WithSession(ctx, session)
		}},
		{"mixed authority", func(ctx context.Context) context.Context {
			identity, _ := app.MessageIdentityFrom(ctx)
			identity.Authority = app.MessageAuthorityPlatformSession
			return app.WithMessageIdentity(ctx, identity)
		}},
		{"platform authority carrying a bearer grant", func(ctx context.Context) context.Context {
			session, _ := SessionFrom(ctx)
			session.Authority = app.MessageAuthorityPlatformSession
			identity, _ := app.MessageIdentityFrom(ctx)
			identity.Authority = app.MessageAuthorityPlatformSession
			return app.WithMessageIdentity(WithSession(ctx, session), identity)
		}},
		{"another device", func(ctx context.Context) context.Context {
			return app.WithMessageIdentity(ctx, app.MessageIdentity{Authority: app.MessageAuthorityBearer, Transport: app.MessageTransportMatrix, DeviceID: "OTHER"})
		}},
		{"server transport", func(ctx context.Context) context.Context {
			return app.WithMessageIdentity(ctx, app.MessageIdentity{Authority: app.MessageAuthorityBearer, Transport: app.MessageTransportServer, DeviceID: "DEVICE"})
		}},
		{"missing family", func(ctx context.Context) context.Context {
			return app.WithMessageIdentity(ctx, app.MessageIdentity{Authority: app.MessageAuthorityBearer, Transport: app.MessageTransportMatrix, DeviceID: "DEVICE"})
		}},
		{"missing client", func(ctx context.Context) context.Context {
			return app.WithMessageIdentity(ctx, app.MessageIdentity{Authority: app.MessageAuthorityBearer, Transport: app.MessageTransportMatrix, DeviceID: "DEVICE", GrantRef: &app.DeviceGrantRef{ConsentRequestID: p.principal.ConsentRequestID}})
		}},
		{"missing consent", func(ctx context.Context) context.Context {
			return app.WithMessageIdentity(ctx, app.MessageIdentity{Authority: app.MessageAuthorityBearer, Transport: app.MessageTransportMatrix, DeviceID: "DEVICE", GrantRef: &app.DeviceGrantRef{ClientID: p.principal.ClientID}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes, state := &sendMessages{}, &stateWriter{}
			send := &SendHandler{Messages: writes, IDs: ids}
			controls := &StateHandler{Messages: state, IDs: ids}
			router := chi.NewRouter()
			Mount(router, RouteGroup{Authenticate: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r.WithContext(tc.change(verified))) })
			}, Routes: func(r chi.Router) {
				send.ConversationMessageRoutes(r)
				controls.ReadMarkerRoutes(r)
				controls.TypingRoutes(r)
				(&SyncRoutes{Envelopes: Envelopes{IDs: ids}}).ConversationStrictRoutes(nil, nil)(r)
			}})
			for _, request := range []struct{ method, path string }{
				{http.MethodGet, "account/whoami"},
				{http.MethodPut, "rooms/" + room + "/send/m.room.message/txn"},
				{http.MethodPut, "rooms/" + room + "/redact/" + target + "/txn"},
				{http.MethodPost, "rooms/" + room + "/receipt/m.read/" + target},
				{http.MethodPost, "rooms/" + room + "/read_markers"},
				{http.MethodPut, "user/" + ids.User(p.principal.EffectiveID) + "/account_data/type"},
				{http.MethodPut, "rooms/" + room + "/typing/" + ids.User(p.principal.EffectiveID)},
			} {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(request.method, "/_matrix/client/v3/"+request.path, strings.NewReader(`{}`)))
				assert.Equal(t, http.StatusUnauthorized, w.Code, request.path)
			}
			assert.Empty(t, writes.inputs)
			assert.Empty(t, state.batches)
		})
	}
}

func TestControlRoutesBoundAndReadTheWholeRequestBeforeWriting(t *testing.T) {
	for _, failure := range []string{"raw limit", "read failure"} {
		t.Run(failure, func(t *testing.T) {
			h, writer, provider, router := stateRouter()
			actor := provider.principal.EffectiveID
			h.Typing = &app.NativeTypingService{}
			room := h.IDs.Room(uuid.New())
			for _, request := range []struct{ method, path string }{
				{http.MethodPost, "rooms/" + room + "/receipt/m.read/" + Event(uuid.New())},
				{http.MethodPost, "rooms/" + room + "/read_markers"},
				{http.MethodPut, "user/" + h.IDs.User(actor) + "/account_data/m.direct"},
				{http.MethodPut, "rooms/" + room + "/typing/" + h.IDs.User(actor)},
			} {
				r := httptest.NewRequest(request.method, "/_matrix/client/v3/"+request.path, strings.NewReader(`{"typing":true}`))
				r.Header.Set("Authorization", "Bearer secret")
				status := http.StatusRequestEntityTooLarge
				if failure == "raw limit" {
					h.MaxRequestBytes = 2
				} else {
					r.Body = io.NopCloser(iotest.ErrReader(errors.New("connection lost")))
					status = http.StatusBadRequest
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				assert.Equal(t, status, w.Code, request.path)
			}
			assert.Empty(t, writer.batches)
		})
	}
}
