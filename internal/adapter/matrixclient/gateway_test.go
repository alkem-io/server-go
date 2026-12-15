package matrixclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func TestGatewayReleasesOnlyTheResolvedPlatformSessionInstance(t *testing.T) {
	const origin = "https://platform.test"
	const endpoint = "/api/auth/matrix/instance"
	instance := uuid.New()
	for _, tc := range []struct {
		name, origin, header string
		state                app.SessionState
		want                 int
		released             bool
	}{
		{"signed in", origin, instance.String(), app.SessionValid, http.StatusNoContent, true},
		{"foreign origin", "https://element.test", instance.String(), app.SessionValid, http.StatusForbidden, false},
		{"malformed tab", origin, "invalid", app.SessionValid, http.StatusBadRequest, false},
		{"signed out", origin, instance.String(), app.SessionAbsent, http.StatusNoContent, false},
		{"expired cookie", origin, instance.String(), app.SessionInvalid, http.StatusNoContent, false},
		{"unavailable", origin, instance.String(), app.SessionUnavailable, http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := livePlatformResolution()
			resolved.State = tc.state
			resolver := &platformResolverWitness{result: resolved}
			releases := 0
			devices := &platformDevicesWitness{release: func(ctx context.Context, session app.SessionResolution, id uuid.UUID) error {
				releases++
				require.Equal(t, resolved.SessionID, session.SessionID)
				require.Equal(t, resolved.Actor.Effective, app.ActorFrom(ctx).Effective)
				require.Equal(t, instance, id)
				return nil
			}}
			gateway, err := NewGateway(&SessionAuth{Resolver: resolver, Devices: devices, Logger: zap.NewNop()}, nil, origin)
			require.NoError(t, err)
			router := chi.NewRouter()
			router.With(SessionInstanceBoundary).Delete(endpoint, gateway.ReleaseInstance)
			request := httptest.NewRequest(http.MethodDelete, endpoint, nil)
			request.Header.Set("Origin", tc.origin)
			request.Header.Set("X-Alkemio-Client", "web")
			request.Header.Set("X-Alkemio-Client-Instance", tc.header)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, tc.want, response.Code, response.Body.String())
			require.Equal(t, tc.released, releases == 1)
			require.Zero(t, devices.calls, "release cannot claim a slot")
			require.Empty(t, resolver.renew)
		})
	}
}

func TestGatewayUsesOneAdmissionForPlatformAndBearerOnTheSameURL(t *testing.T) {
	const endpoint = "/_matrix/client/v3/account/whoami"
	for _, tc := range []struct {
		name           string
		platform       app.SessionState
		marker, bearer bool
		origin         string
		want           int
	}{
		{"platform wins over bearer", app.SessionValid, true, true, "https://platform.test", http.StatusOK},
		{"bearer without platform", app.SessionAbsent, false, true, "https://app.element.io", http.StatusOK},
		{"web marker cannot select platform authentication", app.SessionInvalid, true, true, "https://platform.test", http.StatusOK},
		{"platform origin refused", app.SessionValid, true, true, "https://app.element.io", http.StatusForbidden},
		{"platform tab marker required", app.SessionValid, false, true, "https://platform.test", http.StatusBadRequest},
		{"no credential", app.SessionAbsent, false, false, "", http.StatusUnauthorized},
		{"session store down", app.SessionUnavailable, true, true, "", http.StatusServiceUnavailable},
		{"invalid resolver state", app.SessionState(255), true, true, "", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := livePlatformResolution()
			resolved.State = tc.platform
			resolver := &platformResolverWitness{result: resolved}
			devices := &platformDevicesWitness{}
			platform := &SessionAuth{Resolver: resolver, Devices: devices, Logger: zap.NewNop()}
			bearer, provider := newAuthFixture()
			gateway, err := NewGateway(platform, bearer, "https://platform.test")
			require.NoError(t, err)
			handler := gateway.Admit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, WriteGatewayIdentity(w, r))
				ctx := app.WithActor(t.Context(), app.ActorFrom(r.Context()))
				if resolution, ok := app.SessionResolutionFrom(r.Context()); ok {
					ctx = app.WithSessionResolution(ctx, app.SessionResolution{State: app.SessionValid, ExpiresAt: resolution.ExpiresAt})
				}
				forwarded := r.Clone(ctx)
				forwarded.Header.Set(GatewayIdentityHeader, w.Header().Get(GatewayIdentityHeader))
				gateway.Forwarded(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sess, ok := SessionFrom(r.Context())
					require.True(t, ok)
					if tc.platform == app.SessionValid {
						require.Equal(t, resolved.Actor.Effective, sess.ActorID)
						require.Equal(t, app.MessageAuthorityPlatformSession, sess.Authority)
						require.Empty(t, provider.tokens)
						require.Equal(t, 1, devices.calls)
					} else {
						require.Equal(t, provider.principal.EffectiveID, sess.ActorID)
						require.Equal(t, app.MessageAuthorityBearer, sess.Authority)
						require.Equal(t, []string{"device-token"}, provider.tokens)
					}
					require.Equal(t, 1, resolver.calls, "there is no second initial resolution")
					if tc.platform == app.SessionValid {
						tokens, err := NewSyncTokens(make([]byte, 32))
						require.NoError(t, err)
						delivery := &syncDelivery{id: uuid.New()}
						_, err = delivery.seal(r.Context(), tokens, tokenConversationSnapshot, conversationCursor{})
						require.NoError(t, err)
						var stored expiringDelivery
						require.NoError(t, json.Unmarshal(delivery.value, &stored))
						require.Equal(t, resolved.ExpiresAt.Unix(), stored.ExpiresAtUnix)
						require.Empty(t, resolver.renew)
					}
					whoami(r.Context(), w, MatrixIDs{Server: "test"})
				}), false).ServeHTTP(w, forwarded)
			}), false)
			req := httptest.NewRequest(http.MethodGet, endpoint, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.marker {
				req.Header.Set("X-Alkemio-Client", "web")
				req.Header.Set("X-Alkemio-Client-Instance", uuid.NewString())
			}
			if tc.bearer {
				req.Header.Set("Authorization", "Bearer device-token")
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			require.Equal(t, tc.want, res.Code, res.Body.String())
			if tc.want != http.StatusOK {
				require.Empty(t, provider.tokens)
				require.Zero(t, devices.calls)
			}
		})
	}
}

func TestGatewayRejectsMissingAndMixedForwardedDeviceAssertions(t *testing.T) {
	resolved := livePlatformResolution()
	ctx := app.WithActor(t.Context(), resolved.Actor)
	ref := &app.DeviceGrantRef{ClientID: "element", ConsentRequestID: uuid.New()}
	platform := app.MessageIdentity{DeviceID: uuid.NewString(), Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession}
	bearer := app.MessageIdentity{DeviceID: "device", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityBearer, GrantRef: ref}
	for _, tc := range []struct {
		name, header string
		device       gatewayIdentity
		cookie       bool
	}{
		{name: "bad encoding", header: "invalid+header"},
		{name: "unbound bearer device", device: gatewayIdentity{Device: app.MessageIdentity{DeviceID: bearer.DeviceID, Transport: bearer.Transport, Authority: bearer.Authority}}},
		{name: "platform device without a cookie admission", device: gatewayIdentity{Device: platform}},
		{name: "bearer device with a cookie admission", device: gatewayIdentity{Device: bearer}, cookie: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ctx
			if tc.cookie {
				ctx = app.WithSessionResolution(ctx, resolved)
			}
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
			header := tc.header
			if header == "" {
				raw, err := json.Marshal(tc.device)
				require.NoError(t, err)
				header = base64.RawURLEncoding.EncodeToString(raw)
			}
			r.Header.Set(GatewayIdentityHeader, header)
			gateway := &Gateway{}
			w := httptest.NewRecorder()
			gateway.Forwarded(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("an invalid assertion reached the Matrix API") }), false).ServeHTTP(w, r)
			require.Equal(t, http.StatusUnauthorized, w.Code)
			require.Contains(t, w.Body.String(), "M_UNKNOWN_TOKEN")
		})
	}
}

func TestGatewayLogsWhySessionResolutionFailedUnlessTheClientLeft(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  error
		cancel bool
		want   int
		logged string
	}{
		{"store read failed", logging.Diagnostic("redis session read").Wrap(errors.New("dial tcp 10.0.0.9:6379: refused")), false,
			http.StatusServiceUnavailable, "redis session read"},
		{"renewal failed", logging.Diagnostic("redis session update").Wrap(errors.New("READONLY replica")), false,
			http.StatusServiceUnavailable, "redis session update"},
		{"client left", logging.Diagnostic("redis session read").Wrap(context.Canceled), true,
			middleware.StatusClientClosedRequest, ""},
	} {
		for _, route := range []string{"admit", "release"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				core, logs := observer.New(zap.DebugLevel)
				resolver := &platformResolverWitness{result: app.SessionResolution{State: app.SessionUnavailable, Err: tc.cause}}
				platform := &SessionAuth{Resolver: resolver, Devices: &platformDevicesWitness{}, Logger: zap.New(core)}
				gateway, err := NewGateway(platform, nil, "https://platform.test")
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					cancel()
				}
				router := chi.NewRouter()
				router.Get("/_matrix/client/v3/account/whoami", gateway.Admit(http.NotFoundHandler(), false).ServeHTTP)
				router.With(SessionInstanceBoundary).Delete("/api/auth/matrix/instance", gateway.ReleaseInstance)
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
				if route == "release" {
					req = httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/auth/matrix/instance", nil)
					req.Header.Set("Origin", "https://platform.test")
				}
				req.Header.Set("X-Alkemio-Client", "web")
				req.Header.Set("X-Alkemio-Client-Instance", uuid.NewString())
				res := httptest.NewRecorder()
				router.ServeHTTP(res, req)
				require.Equal(t, tc.want, res.Code, res.Body.String())
				if tc.logged == "" {
					require.Zero(t, logs.Len(), "a request the client abandoned logs nothing")
					return
				}
				entries := logs.All()
				require.Len(t, entries, 1)
				require.Equal(t, "session resolution", entries[0].ContextMap()["stage"])
				require.Equal(t, tc.logged, entries[0].ContextMap()["error"], "the step is named, the Redis text is not")
			})
		}
	}
}
