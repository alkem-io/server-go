package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type matrixKeyDirectoryWitness struct {
	reads, writes int
	actors        []uuid.UUID
	rows          []app.MatrixDevicePublicKey
	readErr       error
}

func (d *matrixKeyDirectoryWitness) ReadMatrixDevicePublicKeys(_ context.Context, actors []uuid.UUID) ([]app.MatrixDevicePublicKey, error) {
	d.reads++
	d.actors = actors
	return d.rows, d.readErr
}

func (d *matrixKeyDirectoryWitness) SetMatrixDevicePublicKey(context.Context, json.RawMessage) error {
	d.writes++
	return nil
}

func TestMatrixKeyRoutesRejectInvalidBoundedRequestsBeforeStorage(t *testing.T) {
	auth, provider := newAuthFixture()
	directory := &matrixKeyDirectoryWitness{}
	const budget = 128
	h := KeyRoutes{Directory: directory, IDs: MatrixIDs{Server: "example.test"}, Logger: auth.Logger, MaxRequestBytes: budget}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: h.Routes})
	owner := h.IDs.User(provider.principal.EffectiveID)
	query := fmt.Sprintf(`{"device_keys":{%q:[]}}`, owner)
	oversized := func(valid string) string { return valid + strings.Repeat(" ", budget+1-len(valid)) }

	for _, tc := range []struct {
		name, route, body, code string
		status                  int
	}{
		{"oversized upload", "upload", oversized(`{}`), "M_TOO_LARGE", http.StatusRequestEntityTooLarge},
		{"oversized query", "query", oversized(query), "M_TOO_LARGE", http.StatusRequestEntityTooLarge},
		{"truncated upload", "upload", `{"device_keys":`, "M_BAD_JSON", http.StatusBadRequest},
		{"non-object device key", "upload", `{"device_keys":[]}`, "M_BAD_JSON", http.StatusBadRequest},
		{"unrecognized upload field", "upload", `{"private_keys":{}}`, "M_BAD_JSON", http.StatusBadRequest},
		{"invalid query device list", "query", fmt.Sprintf(`{"device_keys":{%q:"DEVICE"}}`, owner), "M_BAD_JSON", http.StatusBadRequest},
		{"missing query device map", "query", `{"timeout":10}`, "M_BAD_JSON", http.StatusBadRequest},
		{"unrecognized query field", "query", `{"device_keys":{},"fallback_keys":{}}`, "M_BAD_JSON", http.StatusBadRequest},
		{"missing claim map", "claim", `{"timeout":10}`, "M_BAD_JSON", http.StatusBadRequest},
		{"unrecognized cross-signing field", "device_signing/upload", `{"private_keys":{}}`, "M_BAD_JSON", http.StatusBadRequest},
		{"non-object signatures upload", "signatures/upload", `[]`, "M_BAD_JSON", http.StatusBadRequest},
		{"oversized signatures upload", "signatures/upload", oversized(`{}`), "M_TOO_LARGE", http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := postMatrixKeyRequest(router, tc.route, tc.body)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			var envelope struct {
				Code string `json:"errcode"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
			require.Equal(t, tc.code, envelope.Code)
		})
	}
	require.Zero(t, directory.reads)
	require.Zero(t, directory.writes)
}

func TestMatrixKeyQueryFailsClosedOnDirectoryError(t *testing.T) {
	auth, provider := newAuthFixture()
	actor := provider.principal.EffectiveID
	directory := &matrixKeyDirectoryWitness{
		rows:    []app.MatrixDevicePublicKey{{Actor: actor, Device: provider.principal.DeviceID, Value: json.RawMessage(`{"keys":{"ed25519:DEVICE":"partial-result"}}`)}},
		readErr: errors.New("directory storage interrupted"),
	}
	h := KeyRoutes{Directory: directory, IDs: MatrixIDs{Server: "example.test"}, Logger: auth.Logger, MaxRequestBytes: 4096}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: h.Routes})

	query := fmt.Sprintf(`{"device_keys":{%q:[],"@foreign:elsewhere.test":[]}}`, h.IDs.User(actor))
	response := postMatrixKeyRequest(router, "query", query)
	require.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
	require.JSONEq(t, `{"errcode":"M_UNKNOWN","error":"internal error"}`, response.Body.String())
	require.Equal(t, 1, directory.reads)
	require.Equal(t, []uuid.UUID{actor}, directory.actors)
	require.Zero(t, directory.writes)
}

func TestMatrixCrossSigningUploadsTouchNoStorageOutsideTheCallersDevice(t *testing.T) {
	auth, provider := newAuthFixture()
	directory := &matrixKeyDirectoryWitness{}
	h := KeyRoutes{Directory: directory, IDs: MatrixIDs{Server: "example.test"}, Logger: auth.Logger, MaxRequestBytes: 4096}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: h.Routes})

	response := postMatrixKeyRequest(router, "device_signing/upload", `{"master_key":{},"self_signing_key":{},"user_signing_key":{},"auth":{}}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.JSONEq(t, `{}`, response.Body.String())
	others := fmt.Sprintf(`{%q:{"master-key":{"usage":["master"]}},"@other:example.test":{%q:{}}}`,
		h.IDs.User(provider.principal.EffectiveID), provider.principal.DeviceID)
	response = postMatrixKeyRequest(router, "signatures/upload", others)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.JSONEq(t, `{"failures":{}}`, response.Body.String())
	require.Zero(t, directory.reads)
	require.Zero(t, directory.writes)
}

func postMatrixKeyRequest(router http.Handler, route, content string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/_matrix/client/v3/keys/"+route, strings.NewReader(content))
	request.Header.Set("Authorization", "Bearer resource-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, request)
	return w
}
