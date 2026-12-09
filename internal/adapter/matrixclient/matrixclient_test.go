package matrixclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each group runs behind its own middleware: the strict group refuses a missing bearer while the peek group's
// optional-anonymous middleware lets the read through, and neither middleware leaks onto the other's routes.
func TestMountRunsEachGroupBehindItsOwnMiddleware(t *testing.T) {
	r := chi.NewRouter()
	deny := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { WriteError(w, MissingToken()) })
	}
	allow := func(next http.Handler) http.Handler { return next }
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	Mount(r,
		RouteGroup{Authenticate: deny, Routes: func(r chi.Router) { r.Get("/v3/sync", ok) }},
		RouteGroup{Authenticate: allow, Routes: func(r chi.Router) { r.Get("/v3/rooms/{roomId}/messages", ok) }})
	for path, want := range map[string]int{"/_matrix/client/v3/sync": http.StatusUnauthorized,
		"/_matrix/client/v3/rooms/r/messages": http.StatusOK} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, want, rec.Code, path)
	}
}

// An unserved request answers only after the strict group's authentication: missing credentials get the
// authentication error, an authenticated caller 404 M_UNRECOGNIZED for an unknown endpoint and 405 M_UNRECOGNIZED for
// a known one under another method; the peek group's allowance never extends to what no route serves.
func TestMountAnswersUnrecognizedRequestsAfterTheStrictAuthentication(t *testing.T) {
	r := chi.NewRouter()
	strict := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				WriteError(w, MissingToken())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	allow := func(next http.Handler) http.Handler { return next }
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	Mount(r, RouteGroup{Authenticate: strict, Routes: func(r chi.Router) { r.Put("/v3/rooms/{roomId}/send/{eventType}/{txnId}", ok) }},
		RouteGroup{Authenticate: allow, Routes: func(r chi.Router) { r.Get("/v3/rooms/{roomId}/messages", ok) }})
	for _, tc := range []struct {
		method, path string
		signedIn     bool
		status       int
		code         string
	}{
		{http.MethodPost, "/_matrix/client/v3/search", false, http.StatusUnauthorized, "M_MISSING_TOKEN"},
		{http.MethodPost, "/_matrix/client/v3/search", true, http.StatusNotFound, "M_UNRECOGNIZED"},
		{http.MethodGet, "/_matrix/client/v3/login", true, http.StatusNotFound, "M_UNRECOGNIZED"},
		{http.MethodGet, "/_matrix/client/v3/rooms/r/send/m.room.message/t", true, http.StatusMethodNotAllowed, "M_UNRECOGNIZED"},
		{http.MethodPost, "/_matrix/client/v3/rooms/r/messages", false, http.StatusUnauthorized, "M_MISSING_TOKEN"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.signedIn {
			req.Header.Set("Authorization", "Bearer t")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, tc.status, rec.Code, "%s %s", tc.method, tc.path)
		var body struct {
			Errcode string `json:"errcode"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
		assert.Equal(t, tc.code, body.Errcode, "%s %s", tc.method, tc.path)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/rooms/r/messages", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "served routes keep their own group's middleware")
}

func TestPathParamDecodesClientEscapedIDs(t *testing.T) {
	ids := MatrixIDs{Server: "alkemio.test"}
	room := uuid.New()
	var got string
	r := chi.NewRouter()
	r.Get("/rooms/{roomId}/event/{eventId}", func(_ http.ResponseWriter, r *http.Request) {
		got = PathParam(r, "roomId") + " " + PathParam(r, "eventId")
	})
	escaped := "/rooms/" + strings.ReplaceAll(ids.Room(room), ":", "%3A") + "/event/%24" + room.String()
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, escaped, nil))
	assert.Equal(t, ids.Room(room)+" "+Event(room), got, "matrix-js encodeURIComponent spelling decodes to the codec's form")
}

// Pre-auth Matrix routes owned elsewhere (OIDC auth_metadata) coexist with the mounted client groups:
// the static route is not shadowed and runs without the bearer middleware, in either registration order.
func TestMountLeavesSiblingPreAuthRoutesUnshadowed(t *testing.T) {
	for _, metadataFirst := range []bool{true, false} {
		r := chi.NewRouter()
		meta := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
		deny := func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { WriteError(w, MissingToken()) })
		}
		group := func(r chi.Router) { r.Get("/v3/sync", func(http.ResponseWriter, *http.Request) {}) }
		if metadataFirst {
			r.Get("/_matrix/client/v1/auth_metadata", meta)
			Mount(r, RouteGroup{Authenticate: deny, Routes: group})
		} else {
			Mount(r, RouteGroup{Authenticate: deny, Routes: group})
			r.Get("/_matrix/client/v1/auth_metadata", meta)
		}
		for path, want := range map[string]int{"/_matrix/client/v1/auth_metadata": http.StatusOK, "/_matrix/client/v3/sync": http.StatusUnauthorized} {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, want, rec.Code, "%s (metadata registered first: %v)", path, metadataFirst)
		}
	}
}
