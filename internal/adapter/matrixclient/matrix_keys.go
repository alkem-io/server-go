package matrixclient

import (
	"context"
	"encoding/json"
	"maps"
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
	r.Post("/v3/keys/claim", h.claim)
	r.Post("/v3/keys/device_signing/upload", h.deviceSigning)
	r.Post("/v3/keys/signatures/upload", h.signatures)
	r.Get("/v3/room_keys/version", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, NotFound("no key backup"))
	})
}

// admit returns the verified device's context, session and request body, or writes the error.
func (h *KeyRoutes) admit(w http.ResponseWriter, r *http.Request) (context.Context, Session, []byte, bool) {
	ctx, session, err := verifiedWriteContext(r.Context())
	var body []byte
	if err == nil {
		body, err = readSendBody(w, r, h.MaxRequestBytes)
	}
	if err != nil {
		WriteError(w, err)
		return nil, Session{}, nil, false
	}
	return ctx, session, body, true
}

func (h *KeyRoutes) upload(w http.ResponseWriter, r *http.Request) {
	ctx, session, body, ok := h.admit(w, r)
	if !ok {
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

type deviceKeys struct {
	User       string                       `json:"user_id"`
	Device     string                       `json:"device_id"`
	Algorithms []string                     `json:"algorithms"`
	Keys       map[string]string            `json:"keys"`
	Signatures map[string]map[string]string `json:"signatures"`
}

var deviceKeyFields = []string{"user_id", "device_id", "algorithms", "keys", "signatures"}

func (h *KeyRoutes) saveDeviceKey(ctx context.Context, session Session, raw json.RawMessage) error {
	var device deviceKeys
	if _, err := app.DecodeStrictJSON(raw, &device, deviceKeyFields...); err != nil ||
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
	ctx, _, body, ok := h.admit(w, r)
	if !ok {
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

// claim answers that no one-time keys exist: keys/upload never stores them.
func (h *KeyRoutes) claim(w http.ResponseWriter, r *http.Request) {
	_, _, body, ok := h.admit(w, r)
	if !ok {
		return
	}
	var claim struct {
		Keys    map[string]map[string]string `json:"one_time_keys"`
		Timeout *int64                       `json:"timeout"`
	}
	if _, err := app.DecodeStrictJSON(body, &claim, "one_time_keys", "timeout"); err != nil || claim.Keys == nil {
		WriteError(w, BadJSON("invalid one-time key claim"))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"one_time_keys": map[string]any{}, "failures": map[string]any{}})
}

// deviceSigning accepts the cross-signing keys without storing them. Element's device setup needs this upload to
// succeed; rooms are not encrypted, so keys/query publishes no cross-signing keys.
func (h *KeyRoutes) deviceSigning(w http.ResponseWriter, r *http.Request) {
	_, _, body, ok := h.admit(w, r)
	if !ok {
		return
	}
	if _, err := app.DecodeStrictJSON(body, new(struct{}), "master_key", "self_signing_key", "user_signing_key", "auth"); err != nil {
		WriteError(w, BadJSON("invalid cross-signing keys"))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

// signatures adds the signatures the calling device publishes for its own device keys to the stored keys, so
// keys/query returns them and Element X counts the device as verified. Other entries are ignored: no other key is
// stored. The server does not verify a signature; a client verifies it against the keys.
func (h *KeyRoutes) signatures(w http.ResponseWriter, r *http.Request) {
	ctx, session, body, ok := h.admit(w, r)
	if !ok {
		return
	}
	var upload map[string]map[string]json.RawMessage
	if json.Unmarshal(body, &upload) != nil {
		WriteError(w, BadJSON("invalid signatures upload"))
		return
	}
	failures := map[string]any{}
	user := h.IDs.User(session.ActorID)
	if raw, own := upload[user][session.DeviceID]; own {
		var signed deviceKeys
		if _, err := app.DecodeStrictJSON(raw, &signed, deviceKeyFields...); err != nil {
			WriteError(w, BadJSON("invalid device signatures"))
			return
		}
		added, err := h.addSignatures(ctx, session, signed)
		if err != nil {
			WriteError(w, messageError(ctx, h.Logger, err))
			return
		}
		if !added {
			failures[user] = map[string]any{session.DeviceID: map[string]string{
				"errcode": "M_INVALID_SIGNATURE", "error": "the signed object differs from the uploaded device keys"}}
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"failures": failures})
}

// addSignatures merges signed's signatures into the calling device's stored keys only when signed is that stored
// object apart from its signatures, as the Matrix specification requires; otherwise it reports false and changes nothing.
func (h *KeyRoutes) addSignatures(ctx context.Context, session Session, signed deviceKeys) (bool, error) {
	rows, err := h.Directory.ReadMatrixDevicePublicKeys(ctx, []uuid.UUID{session.ActorID})
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.Device != session.DeviceID {
			continue
		}
		var stored deviceKeys
		if err := json.Unmarshal(row.Value, &stored); err != nil {
			return false, err
		}
		if stored.User != signed.User || stored.Device != signed.Device || !slices.Equal(stored.Algorithms, signed.Algorithms) ||
			!maps.Equal(stored.Keys, signed.Keys) {
			return false, nil
		}
		maps.Copy(stored.Signatures[stored.User], signed.Signatures[stored.User])
		value, _ := json.Marshal(stored)
		return true, h.Directory.SetMatrixDevicePublicKey(ctx, value)
	}
	return false, nil
}
