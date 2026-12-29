package matrixclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

// hubOrigins is the registered innovation hub addresses a gateway admits besides the platform's.
type hubOrigins []string

func (h hubOrigins) IsHubOrigin(_ context.Context, origin string) (bool, error) {
	return slices.Contains(h, origin), nil
}

type hubsUnavailable struct{}

func (hubsUnavailable) IsHubOrigin(context.Context, string) (bool, error) {
	return false, errors.New("hub read failed")
}

// countingHubs counts the reads of the registered hubs.
type countingHubs struct {
	hubOrigins
	reads int
}

func (h *countingHubs) IsHubOrigin(ctx context.Context, origin string) (bool, error) {
	h.reads++
	return h.hubOrigins.IsHubOrigin(ctx, origin)
}

// A chat write from a hub page reads the hubs once (#327). Forward-auth, Boundary over Admit as cmd/core mounts it, decides
// the origin and its admission reuses the verdict. The routed request then carries the identity forward-auth issued.
// A routed request without one, such as a preflight's, decides for itself.
func TestGatewayReadsTheHubsOncePerRequest(t *testing.T) {
	platform := &SessionAuth{Resolver: &platformResolverWitness{result: livePlatformResolution()}, Devices: &platformDevicesWitness{}, Logger: zap.NewNop()}
	hubs := &countingHubs{hubOrigins: hubOrigins{"https://hub.platform.test"}}
	gateway, err := NewGateway(platform, nil, "https://platform.test", hubs)
	require.NoError(t, err)
	write := func(identity string) *http.Request {
		req := httptest.NewRequest(http.MethodPut, "/_matrix/client/v3/rooms/room/send/m.room.message/txn", nil)
		req.Header.Set("X-Forwarded-Host", "hub.platform.test") // the address and the origin name the same hub: one read
		req.Header.Set("Origin", "https://hub.platform.test")
		req.Header.Set("X-Alkemio-Client", "web")
		if identity != "" {
			req.Header.Set(GatewayIdentityHeader, identity)
		}
		return req
	}
	verdict := httptest.NewRecorder()
	gateway.Boundary(gateway.Admit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, WriteGatewayIdentity(w, r))
	}), false)).ServeHTTP(verdict, write(""))
	require.Equal(t, http.StatusOK, verdict.Code, verdict.Body.String())
	identity := verdict.Header().Get(GatewayIdentityHeader)
	require.NotEmpty(t, identity)
	require.Equal(t, 1, hubs.reads, "forward-auth reads the hubs once")
	routed := gateway.Boundary(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	res := httptest.NewRecorder()
	routed.ServeHTTP(res, write(identity))
	require.Equal(t, http.StatusNoContent, res.Code)
	require.Equal(t, 1, hubs.reads, "the routed request carries forward-auth's verdict with its identity")
	res = httptest.NewRecorder()
	routed.ServeHTTP(res, write(""))
	require.Equal(t, http.StatusNoContent, res.Code)
	require.Equal(t, 2, hubs.reads, "a routed request without an identity decides its origin itself")
}

// One rule admits the session path (#327): a browser request is admitted only when its Origin, if any, is exactly its
// own address, as the edge names it in X-Forwarded-Host, and that address is the platform's or a registered hub's.
// Every other case is a refusal row here. Every admitted request is same-origin, so no response carries a CORS grant.
func TestGatewayAdmitsThePlatformAndRegisteredHubAddresses(t *testing.T) {
	for _, tc := range []struct {
		name, host, origin string
		want               int
	}{
		{"platform address without an Origin", "platform.test", "", http.StatusOK},
		{"platform address, same origin", "platform.test", "https://platform.test", http.StatusOK},
		{"hub address without an Origin", "hub.platform.test", "", http.StatusOK},
		{"hub address, same origin", "hub.platform.test", "https://hub.platform.test", http.StatusOK},
		{"platform address from a hub page", "platform.test", "https://hub.platform.test", http.StatusForbidden},
		{"hub address from the platform page", "hub.platform.test", "https://platform.test", http.StatusForbidden},
		{"hub address from another site", "hub.platform.test", "https://app.element.io", http.StatusForbidden},
		{"unregistered subdomain without an Origin", "other.platform.test", "", http.StatusForbidden},
		{"unregistered subdomain, same origin", "other.platform.test", "https://other.platform.test", http.StatusForbidden},
		{"dashboard host without an Origin", "grafana.platform.test", "", http.StatusForbidden},
		{"dashboard host, same origin", "grafana.platform.test", "https://grafana.platform.test", http.StatusForbidden},
		{"dashboard host from the platform page", "grafana.platform.test", "https://platform.test", http.StatusForbidden},
		{"identity host without an Origin", "identity.platform.test", "", http.StatusForbidden},
		{"identity host, same origin", "identity.platform.test", "https://identity.platform.test", http.StatusForbidden},
		{"address outside the platform domain without an Origin", "core.internal", "", http.StatusForbidden},
		{"address outside the platform domain, same origin", "core.internal", "https://core.internal", http.StatusForbidden},
		{"address outside the platform domain from the platform page", "core.internal", "https://platform.test", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform := &SessionAuth{Resolver: &platformResolverWitness{result: livePlatformResolution()}, Devices: &platformDevicesWitness{}, Logger: zap.NewNop()}
			gateway, err := NewGateway(platform, nil, "https://platform.test", hubOrigins{"https://hub.platform.test"})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync", nil)
			req.Header.Set("X-Forwarded-Host", tc.host)
			req.Header.Set("X-Alkemio-Client", "web")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			res := httptest.NewRecorder()
			gateway.Boundary(gateway.Admit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }), false)).
				ServeHTTP(res, req)
			require.Equal(t, tc.want, res.Code, res.Body.String())
			require.Empty(t, res.Header().Get("Access-Control-Allow-Origin"), "the session path grants no CORS")
		})
	}
}

// An origin Core cannot check against the registered hubs is an outage, neither a refusal nor an admission.
func TestGatewayAnswersUnavailableWhenItCannotReadTheHubs(t *testing.T) {
	platform := &SessionAuth{Resolver: &platformResolverWitness{result: livePlatformResolution()}, Devices: &platformDevicesWitness{}, Logger: zap.NewNop()}
	gateway, err := NewGateway(platform, nil, "https://platform.test", hubsUnavailable{})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, "/_matrix/client/v3/rooms/room/send/m.room.message/txn", nil)
	req.Header.Set("X-Forwarded-Host", "hub.platform.test")
	req.Header.Set("Origin", "https://hub.platform.test")
	req.Header.Set("X-Alkemio-Client", "web")
	res := httptest.NewRecorder()
	gateway.Admit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("an unchecked origin reached the API") }), false).ServeHTTP(res, req)
	require.Equal(t, http.StatusServiceUnavailable, res.Code, res.Body.String())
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
		{"registered hub origin", app.SessionValid, true, true, "https://hub.platform.test", http.StatusOK},
		{"platform web marker required", app.SessionValid, false, true, "https://platform.test", http.StatusForbidden},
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
			gateway, err := NewGateway(platform, bearer, "https://platform.test", hubOrigins{"https://hub.platform.test"})
			require.NoError(t, err)
			handler := gateway.Admit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, WriteGatewayIdentity(w, r))
				ctx := app.WithActor(t.Context(), app.ActorFrom(r.Context()))
				if resolution, ok := app.SessionResolutionFrom(r.Context()); ok {
					ctx = app.WithSessionResolution(ctx, app.SessionResolution{State: app.SessionValid, ExpiresAt: resolution.ExpiresAt,
						AbsoluteExpiresAt: resolution.AbsoluteExpiresAt})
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
						require.Equal(t, resolved.AbsoluteExpiresAt.Unix(), stored.ExpiresAtUnix)
						require.Empty(t, resolver.renew)
					}
					whoami(r.Context(), w, MatrixIDs{Server: "test"})
				}), false).ServeHTTP(w, forwarded)
			}), false)
			req := httptest.NewRequest(http.MethodGet, endpoint, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
				req.Header.Set("X-Forwarded-Host", strings.TrimPrefix(tc.origin, "https://")) // same-origin, as the edge names it
			}
			if tc.marker {
				req.Header.Set("X-Alkemio-Client", "web")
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
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			resolver := &platformResolverWitness{result: app.SessionResolution{State: app.SessionUnavailable, Err: tc.cause}}
			platform := &SessionAuth{Resolver: resolver, Devices: &platformDevicesWitness{}, Logger: zap.New(core)}
			gateway, err := NewGateway(platform, nil, "https://platform.test", hubOrigins(nil))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			router := chi.NewRouter()
			router.Get("/_matrix/client/v3/account/whoami", gateway.Admit(http.NotFoundHandler(), false).ServeHTTP)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
			req.Header.Set("X-Alkemio-Client", "web")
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
