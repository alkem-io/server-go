package matrixclient

import (
	"context"
	"crypto/hmac"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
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
	Auth            *Auth
	Directory       app.MatrixDeviceDirectory
	Pushers         MatrixPushers
	MaxRequestBytes int64
}

// MatrixPushers keeps the caller's Matrix pushers (#375).
type MatrixPushers interface {
	MatrixPushers(context.Context) ([]app.MatrixPusher, error)
	SetMatrixPusher(context.Context, app.MatrixPusherRequest) error
}

func (d DeviceRoutes) Mount(r chi.Router) {
	r.Get("/v3/devices", d.devices)
	r.Get("/v3/pushers", d.pushers)
	r.Post("/v3/pushers/set", d.setPusher)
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
	pushers, err := d.Pushers.MatrixPushers(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	WriteJSON(w, http.StatusOK, map[string][]app.MatrixPusher{"pushers": pushers})
}

// setPusher creates, replaces or, with kind null, deletes one of the caller's pushers (Matrix client-server API, POST
// /_matrix/client/v3/pushers/set). Keys the API does not define are ignored, as a homeserver does.
func (d DeviceRoutes) setPusher(w http.ResponseWriter, r *http.Request) {
	if err := requireStockDevice(r.Context()); err != nil {
		WriteError(w, err)
		return
	}
	raw, err := readSendBody(w, r, d.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var body struct {
		app.MatrixPusher
		Kind   *string `json:"kind"`
		Append bool    `json:"append"`
	}
	fields, err := app.DecodeJSONObject(raw, &body)
	if err != nil {
		WriteError(w, BadJSON("invalid pusher"))
		return
	}
	for _, required := range []string{"kind", "app_id", "pushkey"} {
		if _, present := fields[required]; !present {
			WriteError(w, &Error{Status: http.StatusBadRequest, Code: "M_MISSING_PARAM", Message: required + " is required"})
			return
		}
	}
	err = d.Pushers.SetMatrixPusher(r.Context(), app.MatrixPusherRequest{MatrixPusher: body.MatrixPusher, Kind: body.Kind, Append: body.Append})
	switch {
	case errors.Is(err, domain.ErrInvalid):
		WriteError(w, InvalidParam(err.Error()))
	case err != nil:
		WriteError(w, err)
	default:
		WriteJSON(w, http.StatusOK, struct{}{})
	}
}

func requireStockDevice(ctx context.Context) error {
	_, sess, err := verifiedWriteContext(ctx)
	_, ok := ctx.Value(principalKey{}).(app.MatrixPrincipal)
	if err != nil || sess.Authority != app.MessageAuthorityBearer || !ok {
		return UnknownToken(false)
	}
	return nil
}
