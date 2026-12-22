package matrixclient

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // Validates the coturn TURN REST API signature.
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

func TestProtocolBootstrapResponses(t *testing.T) {
	r := chi.NewRouter()
	r.Route("/_matrix/client", (CallProtocol{}).clientRoutes(MatrixIDs{Server: "example.test"}))
	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/v3/account/3pid", http.StatusOK, `{"threepids":[]}`},
		{"/v3/capabilities", http.StatusOK, `{"capabilities":{
			"m.change_password":{"enabled":false},"m.set_displayname":{"enabled":false},"m.set_avatar_url":{"enabled":false},
			"m.3pid_changes":{"enabled":false},"m.get_login_token":{"enabled":false},
			"m.room_versions":{"default":"11","available":{"11":"stable"}}}}`},
		{"/v3/voip/turnServer", http.StatusForbidden, `{"errcode":"M_FORBIDDEN","error":"voice calls are unavailable"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_matrix/client"+tc.path, nil))
			assert.Equal(t, tc.status, w.Code)
			assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
			assert.JSONEq(t, tc.body, w.Body.String())
		})
	}
}

func TestVersionsBypassAuthenticationAndReflectTheMountedSyncProtocol(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		r := chi.NewRouter()
		PublicProtocolRoutes(r, mounted, mounted)
		Mount(r, RouteGroup{Authenticate: func(_ http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
		}, Routes: (CallProtocol{}).clientRoutes(MatrixIDs{Server: "example.test"})})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_matrix/client/versions", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var body struct {
			Versions []string        `json:"versions"`
			Features map[string]bool `json:"unstable_features"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, []string{"v1.1", "v1.2", "v1.3", "v1.4", "v1.5", "v1.6", "v1.7", "v1.8", "v1.9", "v1.10", "v1.11"}, body.Versions)
		assert.Equal(t, mounted, body.Features["org.matrix.simplified_msc3575"])
		assert.Equal(t, mounted, body.Features["org.continuwuity.presence_v2.msc4559"], "MSC4559 rides on sliding sync")
		assert.Equal(t, mounted, body.Features["org.matrix.msc4140"])
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/pushrules/", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code, "bootstrap data still requires the bearer middleware")
	}
}

func TestPublicRefusalsUseTheMatrixEnvelopeOnBothMounts(t *testing.T) {
	r := chi.NewRouter()
	mount := func(r chi.Router) {
		PublicProtocolRoutes(r, true, false)
		Mount(r, RouteGroup{Authenticate: func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { WriteError(w, MissingToken()) })
		}, Routes: (CallProtocol{}).clientRoutes(MatrixIDs{Server: "example.test"})})
	}
	mount(r)
	r.Route("/api/matrix", mount)
	for _, prefix := range []string{"", "/api/matrix"} {
		for _, tc := range []struct {
			method, path, token string
			status              int
			errcode             string
		}{
			{http.MethodPost, "/v3/register?kind=guest", "", http.StatusForbidden, "M_FORBIDDEN"},
			{http.MethodPost, "/v3/register?kind=user", "presented-token", http.StatusForbidden, "M_FORBIDDEN"},
			{http.MethodGet, "/v3/register", "", http.StatusNotFound, "M_UNRECOGNIZED"},
			{http.MethodGet, "/v3/account/3pid", "", http.StatusUnauthorized, "M_MISSING_TOKEN"},
			{http.MethodPost, "/versions", "", http.StatusMethodNotAllowed, "M_UNRECOGNIZED"},
		} {
			t.Run(prefix+tc.method+tc.path, func(t *testing.T) {
				rec := httptest.NewRecorder()
				request := httptest.NewRequest(tc.method, prefix+"/_matrix/client"+tc.path, nil)
				if tc.token != "" {
					request.Header.Set("Authorization", "Bearer "+tc.token)
				}
				r.ServeHTTP(rec, request)
				assert.Equal(t, tc.status, rec.Code)
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				var result struct {
					ErrCode string `json:"errcode"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
				assert.Equal(t, tc.errcode, result.ErrCode)
			})
		}
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/not-matrix", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "404 page not found\n", rec.Body.String())
}

func TestWhoamiReturnsOnlyTheVerifiedEffectiveActorAndDevice(t *testing.T) {
	a, principal := newAuthFixture()
	ids := MatrixIDs{Server: "example.test"}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(a), Routes: (CallProtocol{}).clientRoutes(ids)})
	req := bearerRequest("presented-token")
	req.URL.Path = "/_matrix/client/v3/account/whoami"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, map[string]string{"user_id": ids.User(principal.principal.EffectiveID), "device_id": principal.principal.DeviceID}, body)
	assert.NotContains(t, w.Body.String(), "presented-token")
}

func TestWhoamiFailsClosedWithoutAVerifiedSession(t *testing.T) {
	router := chi.NewRouter()
	router.Route("/_matrix/client", (CallProtocol{}).clientRoutes(MatrixIDs{Server: "example.test"}))
	req := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/account/whoami", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.NotContains(t, w.Body.String(), "user_id")
}

func TestMatrixCallingDiscoveryAndLimitedTURNAccess(t *testing.T) {
	auth, provider := newAuthFixture()
	ids := MatrixIDs{Server: "example.test"}
	calling := CallProtocol{MatrixCalling: config.MatrixCalling{
		LiveKitServiceURL: "https://rtc.example.test/jwt",
		TURNURIs:          []string{"turns:turn.example.test:443?transport=tcp"},
		TURNSharedSecret:  "fixture-turn-secret",
	}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: calling.clientRoutes(ids)})
	const base = "/_matrix/client"
	transports := base + "/unstable/org.matrix.msc4143/rtc/transports"
	turn := base + "/v3/voip/turnServer"

	for _, path := range []string{transports, turn} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusUnauthorized, w.Code)
	}
	get := func(path string) *httptest.ResponseRecorder {
		r := bearerRequest("matrix-session")
		r.URL.Path = path
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w
	}
	require.JSONEq(t, `{"rtc_transports":[{"type":"livekit","livekit_service_url":"https://rtc.example.test/jwt"}]}`, get(transports).Body.String())
	w := get(turn)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var credentials struct {
		URIs     []string `json:"uris"`
		Username string   `json:"username"`
		Password string   `json:"password"`
		TTL      int      `json:"ttl"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &credentials))
	require.Equal(t, calling.TURNURIs, credentials.URIs)
	require.Equal(t, 3600, credentials.TTL)
	expiresRaw, mxid, ok := strings.Cut(credentials.Username, ":")
	require.True(t, ok)
	require.Equal(t, ids.User(provider.principal.EffectiveID), mxid)
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(time.Hour), time.Unix(expires, 0), 2*time.Second)
	mac := hmac.New(sha1.New, []byte(calling.TURNSharedSecret)) //nolint:gosec // Validates the coturn algorithm.
	_, _ = mac.Write([]byte(credentials.Username))
	require.Equal(t, base64.StdEncoding.EncodeToString(mac.Sum(nil)), credentials.Password)
	require.NotContains(t, w.Body.String(), calling.TURNSharedSecret)
}
