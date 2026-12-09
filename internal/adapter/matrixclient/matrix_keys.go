package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type MatrixPublicKeyDirectory interface {
	ReadMatrixDevicePublicKeys(context.Context, []uuid.UUID) ([]app.MatrixDevicePublicKey, error)
	SetMatrixDevicePublicKey(context.Context, json.RawMessage) error
}

type KeyRoutes struct {
	Directory       MatrixPublicKeyDirectory
	IDs             MatrixIDs
	Logger          *zap.Logger
	MaxRequestBytes int64
}

func (h *KeyRoutes) Routes(r chi.Router) {
	r.Post("/v3/keys/upload", h.upload)
	r.Post("/v3/keys/query", h.query)
	r.Get("/v3/room_keys/version", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, NotFound("no key backup"))
	})
}

func (h *KeyRoutes) upload(w http.ResponseWriter, r *http.Request) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var upload struct {
		Device json.RawMessage `json:"device_keys"`
	}
	if _, err := app.DecodeStrictJSON(body, &upload, "device_keys", "one_time_keys", "fallback_keys"); err != nil {
		WriteError(w, BadJSON("invalid key upload"))
		return
	}
	if upload.Device != nil {
		if err := h.saveDeviceKey(ctx, session, upload.Device); err != nil {
			WriteError(w, messageError(ctx, h.Logger, err))
			return
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"one_time_key_counts": map[string]int{}})
}

func (h *KeyRoutes) saveDeviceKey(ctx context.Context, session Session, raw json.RawMessage) error {
	var device struct {
		User       string                       `json:"user_id"`
		Device     string                       `json:"device_id"`
		Algorithms []string                     `json:"algorithms"`
		Keys       map[string]string            `json:"keys"`
		Signatures map[string]map[string]string `json:"signatures"`
	}
	if _, err := app.DecodeStrictJSON(raw, &device, "user_id", "device_id", "algorithms", "keys", "signatures"); err != nil ||
		len(device.Algorithms) == 0 || len(device.Keys) == 0 || len(device.Signatures) != 1 || len(device.Signatures[device.User]) == 0 {
		return BadJSON("invalid public device keys")
	}
	if device.User != h.IDs.User(session.ActorID) || device.Device != session.DeviceID {
		return Forbidden("key owner differs from the authenticated device")
	}
	return h.Directory.SetMatrixDevicePublicKey(ctx, raw)
}

type queryPublicKeysResponse struct {
	Devices     map[string]map[string]json.RawMessage `json:"device_keys"`
	Failures    map[string]any                        `json:"failures"`
	Master      map[string]json.RawMessage            `json:"master_keys"`
	SelfSigning map[string]json.RawMessage            `json:"self_signing_keys"`
	UserSigning map[string]json.RawMessage            `json:"user_signing_keys"`
}

func (h *KeyRoutes) query(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var request struct {
		Devices map[string][]string `json:"device_keys"`
		Timeout *int64              `json:"timeout"`
	}
	if _, err := app.DecodeStrictJSON(body, &request, "device_keys", "timeout", "token"); err != nil || request.Devices == nil {
		WriteError(w, BadJSON("invalid device keys query"))
		return
	}
	response := queryPublicKeysResponse{
		Devices: map[string]map[string]json.RawMessage{}, Failures: map[string]any{},
		Master: map[string]json.RawMessage{}, SelfSigning: map[string]json.RawMessage{}, UserSigning: map[string]json.RawMessage{},
	}
	actors := make([]uuid.UUID, 0, len(request.Devices))
	for user := range request.Devices {
		response.Devices[user] = map[string]json.RawMessage{}
		if actor, err := h.IDs.ParseUser(user); err == nil {
			actors = append(actors, actor)
		}
	}
	if len(actors) > 0 {
		rows, err := h.Directory.ReadMatrixDevicePublicKeys(ctx, actors)
		if err != nil {
			WriteError(w, messageError(ctx, h.Logger, err))
			return
		}
		for _, row := range rows {
			user := h.IDs.User(row.Actor)
			devices, requested := request.Devices[user]
			if requested && (len(devices) == 0 || slices.Contains(devices, row.Device)) {
				response.Devices[user][row.Device] = row.Value
			}
		}
	}
	WriteJSON(w, http.StatusOK, response)
}
