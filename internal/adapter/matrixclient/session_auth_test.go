package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

type platformResolverWitness struct {
	result app.SessionResolution
	calls  int
	renew  []app.SessionRenewal
}

func (r *platformResolverWitness) Resolve(context.Context, *http.Request) app.SessionResolution {
	r.calls++
	return r.result
}

func (r *platformResolverWitness) ApplyRenewal(_ http.ResponseWriter, renewal app.SessionRenewal) {
	r.renew = append(r.renew, renewal)
}

type platformDevicesWitness struct {
	err     error
	calls   int
	actor   app.ActorContext
	release func(context.Context, app.SessionResolution, uuid.UUID) error
}

func (d *platformDevicesWitness) Release(ctx context.Context, resolved app.SessionResolution, instance uuid.UUID) error {
	return d.release(ctx, resolved, instance)
}

func (d *platformDevicesWitness) Admit(ctx context.Context, resolved app.SessionResolution, _ uuid.UUID) (uuid.UUID, error) {
	d.calls++
	d.actor = app.ActorFrom(ctx)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(resolved.SessionID)), d.err
}

func livePlatformResolution() app.SessionResolution {
	actor := uuid.New()
	return app.SessionResolution{State: app.SessionValid,
		Actor:     app.ActorContext{Requester: actor, Effective: actor, Authentication: app.SessionInfo{Authenticated: true}},
		SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(time.Hour), AbsoluteExpiresAt: time.Now().Add(24 * time.Hour)}
}

func sessionRequest(t *testing.T, h http.Handler, instance uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
	req.Header.Set("X-Alkemio-Client", "web")
	req.Header.Set("X-Alkemio-Client-Instance", instance.String())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func platformTestRouter(t *testing.T, entry *SessionAuth, peek bool, operation http.Handler) http.Handler {
	t.Helper()
	gateway, err := NewGateway(entry, nil, "https://platform.test")
	require.NoError(t, err)
	return gateway.Boundary(gateway.Admit(operation, peek))
}

func TestSessionEntryKeepsAbsentInvalidAndUnavailableDistinct(t *testing.T) {
	for _, tc := range []struct {
		state  app.SessionState
		peek   bool
		status int
	}{
		{app.SessionAbsent, false, http.StatusUnauthorized},
		{app.SessionAbsent, true, http.StatusNoContent},
		{app.SessionInvalid, false, http.StatusUnauthorized},
		{app.SessionInvalid, true, http.StatusUnauthorized},
		{app.SessionUnavailable, false, http.StatusServiceUnavailable},
		{app.SessionUnavailable, true, http.StatusServiceUnavailable},
		{app.SessionState(255), true, http.StatusInternalServerError},
	} {
		resolver := &platformResolverWitness{result: app.SessionResolution{State: tc.state}}
		devices := &platformDevicesWitness{}
		entry := &SessionAuth{Resolver: resolver, Devices: devices, Logger: zap.NewNop()}
		called := false
		h := platformTestRouter(t, entry, tc.peek, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			actor := app.ActorFrom(r.Context())
			require.True(t, actor.Anonymous)
			sess, ok := SessionFrom(r.Context())
			require.True(t, ok)
			require.Empty(t, sess.DeviceID)
			require.Zero(t, sess.Authority)
			_, bound := app.MessageIdentityFrom(r.Context())
			require.False(t, bound)
			w.WriteHeader(http.StatusNoContent)
		}))
		response := sessionRequest(t, h, uuid.New())
		require.Equal(t, tc.status, response.Code, response.Body.String())
		require.Equal(t, tc.status == http.StatusNoContent, called)
		require.Zero(t, devices.calls, "anonymous, invalid and unavailable entries allocate no device")
		if tc.state == app.SessionUnavailable {
			require.Equal(t, "5", response.Header().Get("Retry-After"))
		}
	}
}

func TestSessionEntryWhoamiSharesTheDeviceAndBindsTheResolvedPair(t *testing.T) {
	resolved := livePlatformResolution()
	resolved.Actor.Requester = uuid.New()
	resolved.Renewal = &app.SessionRenewal{Value: "renewed", ExpiresAt: resolved.ExpiresAt}
	resolver := &platformResolverWitness{result: resolved}
	devices := &platformDevicesWitness{}
	entry := &SessionAuth{Resolver: resolver, Devices: devices, Logger: zap.NewNop()}
	router := chi.NewRouter()
	gateway, err := NewGateway(entry, nil, "https://platform.test")
	require.NoError(t, err)
	Mount(router, RouteGroup{Authenticate: func(next http.Handler) http.Handler { return gateway.Admit(next, false) }, Routes: (CallProtocol{}).clientRoutes(MatrixIDs{Server: "test"})})
	boundary := gateway.Boundary
	first, second := uuid.New(), uuid.New()
	seen := make([]string, 0, 3)
	for _, instance := range []uuid.UUID{first, second, first} {
		response := sessionRequest(t, boundary(router), instance)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var body map[string]string
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		require.Equal(t, "@"+resolved.Actor.Effective.String()+":test", body["user_id"])
		require.NotContains(t, response.Body.String(), resolved.SessionID)
		seen = append(seen, body["device_id"])
	}
	require.Equal(t, seen[0], seen[2])
	require.Equal(t, seen[0], seen[1])
	require.Equal(t, resolved.Actor, devices.actor)
	require.Len(t, resolver.renew, 3)
}

func TestSessionAdmissionRacesNeverBecomeAnonymousOrAReset(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrNotFound, http.StatusUnauthorized, "M_UNKNOWN_TOKEN"},
		{&session.TerminatedError{Reason: "logout"}, http.StatusUnauthorized, "M_UNKNOWN_TOKEN"},
		{app.ErrMatrixClientInstanceLimit, http.StatusForbidden, "io.alkemio.client_instance_limit"},
		{errors.New("store outage"), http.StatusServiceUnavailable, "M_UNKNOWN"},
		{domain.ErrKindUnbound, http.StatusInternalServerError, "M_UNKNOWN"},
	} {
		resolver := &platformResolverWitness{result: livePlatformResolution()}
		devices := &platformDevicesWitness{err: tc.err}
		entry := &SessionAuth{Resolver: resolver, Devices: devices, Logger: zap.NewNop()}
		h := platformTestRouter(t, entry, true, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("refused admission reached a peek")
		}))
		response := sessionRequest(t, h, uuid.New())
		require.Equal(t, tc.status, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), tc.code)
		require.NotContains(t, response.Body.String(), "sync_reset")
	}
}

func TestSessionEntryRefusesMissingBoundaryAndExpiredSession(t *testing.T) {
	resolver := &platformResolverWitness{result: livePlatformResolution()}
	devices := &platformDevicesWitness{}
	entry := &SessionAuth{Resolver: resolver, Devices: devices, Logger: zap.NewNop()}
	operation := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("invalid entry reached an operation") })
	response := httptest.NewRecorder()
	missing := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
	missing.Header.Set("X-Alkemio-Client", "web")
	platformTestRouter(t, entry, false, operation).ServeHTTP(response, missing)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Equal(t, 1, resolver.calls, "resolve the platform session before selecting its authentication path")
	require.Zero(t, devices.calls, "invalid instances never reach device admission")
	resolver.result = livePlatformResolution()
	resolver.result.ExpiresAt = time.Now().Add(-time.Second)
	response = sessionRequest(t, platformTestRouter(t, entry, false, operation), uuid.New())
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Zero(t, devices.calls)
}
