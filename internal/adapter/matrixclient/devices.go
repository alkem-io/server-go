package matrixclient

import (
	"context"
	"crypto/hmac"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const (
	deviceIntentKind     = "device-removal"
	deviceIntentLifetime = 10 * time.Minute
)

type DeviceRemovalIntent struct {
	Actor    uuid.UUID `json:"actor"`
	Subject  uuid.UUID `json:"subject"`
	DeviceID string    `json:"device_id"`
	IssuedAt time.Time `json:"issued_at"`
}

func (t *SyncTokens) SealDeviceRemoval(intent DeviceRemovalIntent) (string, error) {
	return t.seal(deviceIntentKind, intent)
}

func (t *SyncTokens) OpenDeviceRemoval(token string) (DeviceRemovalIntent, error) {
	var intent DeviceRemovalIntent
	if err := t.open(token, deviceIntentKind, &intent); err != nil {
		return DeviceRemovalIntent{}, err
	}
	if !time.Now().Before(intent.IssuedAt.Add(deviceIntentLifetime)) {
		return DeviceRemovalIntent{}, ErrSyncToken
	}
	return intent, nil
}

func (t *SyncTokens) DeviceConfirmation(intent, cookie string) string {
	return b64.EncodeToString(t.mac([]byte("device-confirm\x00" + intent + "\x00" + cookie)))
}

func (t *SyncTokens) MatchesDeviceConfirmation(intent, cookie, proof string) bool {
	return hmac.Equal([]byte(t.DeviceConfirmation(intent, cookie)), []byte(proof))
}

type DeviceRoutes struct {
	Auth      *Auth
	Directory app.MatrixDeviceDirectory
}

func (d DeviceRoutes) Mount(r chi.Router) {
	r.Get("/v3/devices", d.devices)
	r.Get("/v3/pushers", d.pushers)
}

func (d DeviceRoutes) devices(w http.ResponseWriter, r *http.Request) {
	if err := requireStockDevice(r.Context()); err != nil {
		WriteError(w, err)
		return
	}
	ids, err := d.Directory.LiveMatrixDeviceIDs(r.Context())
	if err != nil {
		WriteError(w, d.Auth.unavailable(r.Context(), "matrix device listing unavailable"))
		return
	}
	type device struct {
		ID string `json:"device_id"`
	}
	list := make([]device, 0, len(ids))
	for _, id := range ids {
		list = append(list, device{ID: id})
	}
	w.Header().Set("Cache-Control", "no-store")
	WriteJSON(w, http.StatusOK, map[string][]device{"devices": list})
}

func (d DeviceRoutes) pushers(w http.ResponseWriter, r *http.Request) {
	if err := requireStockDevice(r.Context()); err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// Core has no Matrix pusher registration route or registered Matrix pushers.
	WriteJSON(w, http.StatusOK, map[string][]struct{}{"pushers": {}})
}

func requireStockDevice(ctx context.Context) error {
	_, sess, err := verifiedWriteContext(ctx)
	_, ok := ctx.Value(principalKey{}).(app.MatrixPrincipal)
	if err != nil || sess.Authority != app.MessageAuthorityBearer || !ok {
		return UnknownToken(false)
	}
	return nil
}
