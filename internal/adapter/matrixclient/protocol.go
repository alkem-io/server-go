package matrixclient

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // Fixed by the coturn TURN REST API.
	"encoding/base64"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/alkem-io/server-go/internal/config"
)

const nativeRoomVersion = "11"

type CallProtocol struct {
	config.MatrixCalling
	Tokens *SyncTokens
}

func (c CallProtocol) LiveKitTransports() []map[string]string {
	return []map[string]string{{"type": "livekit", "livekit_service_url": c.LiveKitServiceURL}}
}

func (c CallProtocol) clientRoutes(ids MatrixIDs) func(chi.Router) {
	return func(r chi.Router) {
		r.Get("/v3/account/whoami", func(w http.ResponseWriter, r *http.Request) {
			whoami(r.Context(), w, ids)
		})
		r.Get("/v3/capabilities", func(w http.ResponseWriter, _ *http.Request) {
			disabled := map[string]bool{"enabled": false}
			WriteJSON(w, http.StatusOK, map[string]any{"capabilities": map[string]any{
				"m.change_password": disabled, "m.set_displayname": disabled, "m.set_avatar_url": disabled,
				"m.3pid_changes": disabled, "m.get_login_token": disabled,
				"m.room_versions": map[string]any{"default": nativeRoomVersion, "available": map[string]string{nativeRoomVersion: "stable"}},
			}})
		})
		r.Get("/v3/account/3pid", func(w http.ResponseWriter, _ *http.Request) {
			WriteJSON(w, http.StatusOK, map[string][]struct{}{"threepids": {}})
		})
		r.Get("/v3/pushrules/", func(w http.ResponseWriter, _ *http.Request) {
			WriteJSON(w, http.StatusOK, map[string]any{"global": struct{}{}})
		})
		r.Get("/v3/thirdparty/protocols", func(w http.ResponseWriter, _ *http.Request) {
			WriteJSON(w, http.StatusOK, struct{}{})
		})
		r.Get("/v3/voip/turnServer", func(w http.ResponseWriter, r *http.Request) {
			c.turnCredentials(w, r, ids)
		})
		if c.LiveKitServiceURL != "" {
			r.Get("/unstable/org.matrix.msc4143/rtc/transports", func(w http.ResponseWriter, _ *http.Request) {
				WriteJSON(w, http.StatusOK, map[string]any{"rtc_transports": c.LiveKitTransports()})
			})
			r.Post("/v3/user/{userId}/openid/request_token", func(w http.ResponseWriter, r *http.Request) {
				c.issueOpenID(w, r, ids)
			})
		}
	}
}

const turnCredentialTTL = time.Hour

func (c CallProtocol) turnCredentials(w http.ResponseWriter, r *http.Request, ids MatrixIDs) {
	if len(c.TURNURIs) == 0 {
		WriteError(w, Forbidden("voice calls are unavailable"))
		return
	}
	_, sess, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	username := strconv.FormatInt(time.Now().Add(turnCredentialTTL).Unix(), 10) + ":" + ids.User(sess.ActorID)
	mac := hmac.New(sha1.New, []byte(c.TURNSharedSecret)) //nolint:gosec // coturn verifies HMAC-SHA1 only.
	_, _ = mac.Write([]byte(username))
	w.Header().Set("Cache-Control", "no-store")
	WriteJSON(w, http.StatusOK, map[string]any{
		"uris": c.TURNURIs, "username": username, "password": base64.StdEncoding.EncodeToString(mac.Sum(nil)),
		"ttl": int(turnCredentialTTL / time.Second),
	})
}

func whoami(ctx context.Context, w http.ResponseWriter, ids MatrixIDs) {
	_, s, err := verifiedWriteContext(ctx)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"user_id": ids.User(s.ActorID), "device_id": s.DeviceID})
}

// PublicProtocolRoutes registers discovery and closed registration outside the authenticated Matrix mount.
func PublicProtocolRoutes(r chi.Router, slidingSync, delayedEvents bool) {
	r.Handle("/_matrix/client/v3/register", unrecognized(http.StatusNotFound))
	r.Post("/_matrix/client/v3/register", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, Forbidden("registration is not available"))
	})
	r.Handle("/_matrix/client/versions", unrecognized(http.StatusMethodNotAllowed))
	r.Get("/_matrix/client/versions", func(w http.ResponseWriter, _ *http.Request) {
		features := map[string]bool{}
		if slidingSync {
			features["org.matrix.simplified_msc3575"] = true
		}
		if delayedEvents {
			features["org.matrix.msc4140"] = true
		}
		WriteJSON(w, http.StatusOK, struct {
			Versions []string        `json:"versions"`
			Features map[string]bool `json:"unstable_features"`
		}{[]string{"v1.1", "v1.2", "v1.3", "v1.4", "v1.5", "v1.6", "v1.7", "v1.8", "v1.9", "v1.10", "v1.11"},
			features})
	})
}
