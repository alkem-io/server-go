package postgres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestMatrixPublicKeysPersistOnlyForTheVerifiedDevice(t *testing.T) {
	t.Parallel()
	f := newNativeIdentityFixture(t)
	other, _ := modelUser(t, f.pool)
	reader := f.withBearer(t, other)
	ids := matrixclient.MatrixIDs{Server: "platform.test"}
	routes := &matrixclient.KeyRoutes{Directory: f.store, IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 64 << 10}
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			signer := f
			switch r.Header.Get("Authorization") {
			case "Bearer uploader":
			case "Bearer reader":
				signer = reader
			default:
				next.ServeHTTP(w, r)
				return
			}
			ctx := matrixclient.WithSession(signer.context(r.Context()), matrixclient.Session{
				ActorID: signer.actor, DeviceID: "native-writer-device", Authority: app.MessageAuthorityBearer,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	router := chi.NewRouter()
	matrixclient.Mount(router, matrixclient.RouteGroup{Authenticate: auth, Routes: routes.Routes})

	call := func(method, path, input, authorization string, want int) string {
		t.Helper()
		request := httptest.NewRequest(method, "/_matrix/client/v3/"+path, strings.NewReader(input))
		request.Header.Set("Authorization", authorization)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, request)
		require.Equal(t, want, out.Code, out.Body.String())
		return out.Body.String()
	}
	owner, viewer := ids.User(f.actor), ids.User(reader.actor)
	foreign := "@m:elsewhere.test"
	device := "native-writer-device"
	deviceKeys := fmt.Sprintf(`{"user_id":%q,"device_id":%q,"algorithms":["m.olm.v1.curve25519-aes-sha2"],"keys":{"curve25519:%s":"publicKey"},"signatures":{%q:{"ed25519:%s":"publicSignature"}}}`,
		owner, device, device, owner, device)
	payload := fmt.Sprintf(`{"device_keys":%s,"one_time_keys":{"signed_curve25519:1":{"key":"transient-key"}},"fallback_keys":{"signed_curve25519:2":{"key":"transient-fallback"}}}`, deviceKeys)
	query := fmt.Sprintf(`{"timeout":10000,"device_keys":{%q:[],%q:[],%q:[]}}`, owner, viewer, foreign)
	empty := fmt.Sprintf(`{"device_keys":{%q:{},%q:{},%q:{}},"failures":{},"master_keys":{},"self_signing_keys":{},"user_signing_keys":{}}`, owner, viewer, foreign)
	require.JSONEq(t, empty, call(http.MethodPost, "keys/query", query, "Bearer reader", http.StatusOK))
	call(http.MethodPost, "keys/query", query, "", http.StatusUnauthorized)
	call(http.MethodPost, "keys/upload", payload, "", http.StatusUnauthorized)
	call(http.MethodPost, "keys/upload", payload, "Bearer reader", http.StatusForbidden)
	call(http.MethodPost, "keys/upload", strings.Replace(payload, device, "unverified-device", 1), "Bearer uploader", http.StatusForbidden)
	call(http.MethodPost, "keys/upload", `{"device_keys":{"private_key":"must-never-persist"}}`, "Bearer uploader", http.StatusBadRequest)
	require.JSONEq(t, `{"one_time_key_counts":{}}`, call(http.MethodPost, "keys/upload", `{"one_time_keys":{"x":"ignored"}}`, "Bearer uploader", http.StatusOK))
	require.JSONEq(t, empty, call(http.MethodPost, "keys/query", query, "Bearer reader", http.StatusOK))
	require.JSONEq(t, `{"one_time_key_counts":{}}`, call(http.MethodPost, "keys/upload", payload, "Bearer uploader", http.StatusOK))

	ctx := f.context(t.Context())
	session := app.WithMessageIdentity(ctx, app.MessageIdentity{
		DeviceID: device, Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession,
	})
	require.ErrorIs(t, f.store.SetMatrixDevicePublicKey(session, json.RawMessage(deviceKeys)), domain.ErrForbidden)
	_, err := f.store.ReadMatrixDevicePublicKeys(session, []uuid.UUID{f.actor})
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.ErrorIs(t, f.store.SetMatrixDevicePublicKey(ctx, json.RawMessage(`{"keys":{"private_key":"must-not-replace-keys"}}`)), domain.ErrInvalid)

	var stored []byte
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT a.value FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE t.namespace='native' AND t.name='matrix_public_keys' AND a.entity_id=$1 AND a.actor_id=$1 AND a.state_key=$2`, f.actor, device).Scan(&stored))
	require.JSONEq(t, deviceKeys, string(stored), "one-time and fallback keys never enter the stored public object")
	withDevice := fmt.Sprintf(`{"device_keys":{%q:{%q:%s},%q:{},%q:{}},"failures":{},"master_keys":{},"self_signing_keys":{},"user_signing_keys":{}}`, owner, device, deviceKeys, viewer, foreign)
	require.JSONEq(t, withDevice, call(http.MethodPost, "keys/query", query, "Bearer reader", http.StatusOK))
	otherDevice := fmt.Sprintf(`{"device_keys":{%q:["another-device"],%q:[],%q:[]}}`, owner, viewer, foreign)
	require.JSONEq(t, empty, call(http.MethodPost, "keys/query", otherDevice, "Bearer reader", http.StatusOK))

	grant, err := f.store.DeviceGrants().DeviceGrant(ctx, f.actor, device)
	require.NoError(t, err)
	require.NoError(t, f.store.DeviceGrants().MarkDeviceGrantRevoked(ctx, *grant))
	require.ErrorIs(t, f.store.SetMatrixDevicePublicKey(ctx, json.RawMessage(deviceKeys)), domain.ErrForbidden)
	require.JSONEq(t, empty, call(http.MethodPost, "keys/query", query, "Bearer reader", http.StatusOK))
	call(http.MethodPost, "keys/upload", payload, "Bearer uploader", http.StatusUnauthorized)
	var remaining int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE t.namespace='native' AND t.name='matrix_public_keys' AND a.entity_id=$1`, f.actor).Scan(&remaining))
	require.Zero(t, remaining, "revocation physically removes this device's keys")

	var backup struct {
		Error string `json:"errcode"`
	}
	require.NoError(t, json.Unmarshal([]byte(call(http.MethodGet, "room_keys/version", "", "Bearer reader", http.StatusNotFound)), &backup))
	require.Equal(t, "M_NOT_FOUND", backup.Error)
	require.Contains(t, call(http.MethodGet, "unstable/org.matrix.msc3814.v1/dehydrated_device", "", "Bearer reader", http.StatusNotFound), "M_UNRECOGNIZED")
	require.Contains(t, call(http.MethodPost, "keys/claim", `{"one_time_keys":{}}`, "Bearer reader", http.StatusNotFound), "M_UNRECOGNIZED")
}
