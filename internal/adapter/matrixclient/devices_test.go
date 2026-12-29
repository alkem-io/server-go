package matrixclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type matrixDeviceDirectoryWitness struct {
	ids    []string
	err    error
	actors []app.ActorContext
}

func (d *matrixDeviceDirectoryWitness) LiveMatrixDeviceIDs(ctx context.Context) ([]string, error) {
	d.actors = append(d.actors, app.ActorFrom(ctx))
	return d.ids, d.err
}

type matrixPushersWitness struct {
	actors []app.ActorContext
	set    []app.MatrixPusherRequest
}

func (p *matrixPushersWitness) MatrixPushers(ctx context.Context) ([]app.MatrixPusher, error) {
	p.actors = append(p.actors, app.ActorFrom(ctx))
	return []app.MatrixPusher{}, nil
}

func (p *matrixPushersWitness) SetMatrixPusher(ctx context.Context, request app.MatrixPusherRequest) error {
	p.actors, p.set = append(p.actors, app.ActorFrom(ctx)), append(p.set, request)
	return nil
}

func TestMatrixDevicesUseTheAdmittedBearer(t *testing.T) {
	auth, provider := newAuthFixture()
	directory := &matrixDeviceDirectoryWitness{ids: []string{"DEVICE", "OTHER"}}
	pushers := &matrixPushersWitness{}
	devices := DeviceRoutes{Auth: auth, Directory: directory, Pushers: pushers, MaxRequestBytes: 4096}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: devices.Mount})
	for _, read := range []struct{ path, wire string }{
		{"/v3/devices", `{"devices":[{"device_id":"DEVICE"},{"device_id":"OTHER"}]}`},
		{"/v3/pushers", `{"pushers":[]}`},
	} {
		for range 2 {
			got := deviceRouteRequest(router, http.MethodGet, read.path)
			require.Equal(t, http.StatusOK, got.Code)
			require.JSONEq(t, read.wire, got.Body.String())
			require.Equal(t, "no-store", got.Header().Get("Cache-Control"))
		}
	}
	require.Len(t, directory.actors, 2, "pushers does not read the device directory")
	require.Len(t, pushers.actors, 2)
	for _, actor := range append(directory.actors, pushers.actors...) {
		require.Equal(t, provider.principal.EffectiveID, actor.Effective)
		require.Equal(t, provider.principal.Subject, actor.KratosID)
	}
	// A pusher binds to the grant's one device (#270), which the bearer names.
	require.Equal(t, &app.MatrixDevice{ID: provider.principal.DeviceID, Family: provider.principal.ConsentRequestID}, pushers.actors[0].Authentication.Device)
	directory.ids = nil
	empty := deviceRouteRequest(router, http.MethodGet, "/v3/devices")
	require.Equal(t, http.StatusOK, empty.Code)
	require.JSONEq(t, `{"devices":[]}`, empty.Body.String())

	directory.err = domain.ErrUnavailable
	failed := deviceRouteRequest(router, http.MethodGet, "/v3/devices")
	require.Equal(t, http.StatusServiceUnavailable, failed.Code)
	require.Contains(t, failed.Body.String(), "M_UNKNOWN")
	require.NotContains(t, failed.Body.String(), "device_id")

	for _, write := range []struct{ method, path string }{
		{http.MethodDelete, "/v3/devices/OTHER"},
		{http.MethodPost, "/v3/delete_devices"},
	} {
		got := deviceRouteRequest(router, write.method, write.path)
		require.Equal(t, http.StatusNotFound, got.Code, "a bearer cannot delete another device")
		require.Contains(t, got.Body.String(), "M_UNRECOGNIZED")
	}
}

func TestMatrixDeviceReadsRefuseNonStockSessions(t *testing.T) {
	for _, tc := range []struct {
		name, token, code string
		web               bool
		platform          app.SessionState
		authErr           error
	}{
		{name: "missing", code: "M_MISSING_TOKEN", platform: app.SessionAbsent},
		{name: "invalid bearer", token: "invalid", code: "M_UNKNOWN_TOKEN", platform: app.SessionAbsent, authErr: app.ErrUnauthenticated},
		{name: "anonymous web guest", web: true, code: "M_UNKNOWN_TOKEN", platform: app.SessionAbsent},
		{name: "signed-in platform session", web: true, code: "M_UNKNOWN_TOKEN", platform: app.SessionValid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth, provider := newAuthFixture()
			provider.authErr = tc.authErr
			resolved := livePlatformResolution()
			resolved.State = tc.platform
			platform := &SessionAuth{
				Resolver: &platformResolverWitness{result: resolved}, Devices: &platformDevicesWitness{}, Logger: auth.Logger,
			}
			gateway, err := NewGateway(platform, auth, "https://platform.test", hubOrigins(nil))
			require.NoError(t, err)
			directory, pushers := &matrixDeviceDirectoryWitness{}, &matrixPushersWitness{}
			devices := DeviceRoutes{Auth: auth, Directory: directory, Pushers: pushers, MaxRequestBytes: 4096}
			router := chi.NewRouter()
			// A gateway-admitted anonymous viewer can access peek routes only.
			Mount(router, RouteGroup{Authenticate: func(next http.Handler) http.Handler { return gateway.Admit(next, true) }, Routes: devices.Mount})
			for _, path := range []string{"/v3/devices", "/v3/pushers"} {
				req := httptest.NewRequest(http.MethodGet, "https://platform.test/_matrix/client"+path, nil)
				if tc.token != "" {
					req.Header.Set("Authorization", "Bearer "+tc.token)
				}
				if tc.web {
					req.Header.Set("X-Alkemio-Client", "web")
				}
				got := httptest.NewRecorder()
				router.ServeHTTP(got, req)
				require.Equal(t, http.StatusUnauthorized, got.Code)
				require.Contains(t, got.Body.String(), tc.code)
			}
			require.Empty(t, directory.actors)
			require.Empty(t, pushers.actors)
		})
	}
}

func deviceRouteRequest(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://platform.test/_matrix/client"+path, nil)
	req.Header.Set("Authorization", "Bearer token")
	got := httptest.NewRecorder()
	handler.ServeHTTP(got, req)
	return got
}

func TestMatrixDeviceRemovalIntentAndProof(t *testing.T) {
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	intent := DeviceRemovalIntent{Actor: uuid.New(), Subject: uuid.New(), DeviceID: "DEVICE", IssuedAt: time.Now().UTC().Truncate(time.Second)}
	token, err := tokens.SealDeviceRemoval(intent)
	require.NoError(t, err)
	opened, err := tokens.OpenDeviceRemoval(token)
	require.NoError(t, err)
	require.Equal(t, intent, opened)

	body, signature, ok := strings.Cut(token, ".")
	require.True(t, ok)
	tampered := b64.EncodeToString([]byte(strings.Replace(mustDecode(t, body), `"DEVICE"`, `"OTHER"`, 1))) + "." + signature
	_, err = tokens.OpenDeviceRemoval(tampered)
	require.ErrorIs(t, err, ErrSyncToken)

	intent.IssuedAt = intent.IssuedAt.Add(-time.Hour)
	expired, err := tokens.SealDeviceRemoval(intent)
	require.NoError(t, err)
	_, err = tokens.OpenDeviceRemoval(expired)
	require.ErrorIs(t, err, ErrSyncToken)

	proof := tokens.DeviceConfirmation(token, "browser-session")
	require.True(t, tokens.MatchesDeviceConfirmation(token, "browser-session", proof))
	require.False(t, tokens.MatchesDeviceConfirmation(token, "other-browser-session", proof))
	require.False(t, tokens.MatchesDeviceConfirmation(tampered, "browser-session", proof))
}
