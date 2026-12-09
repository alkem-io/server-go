package matrixclient

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type MatrixPresenceWriter interface {
	SetMatrixPresence(context.Context, string, string, time.Duration) error
}

func syncPresenceMode(query url.Values, body *string) (string, error) {
	if body != nil {
		return presenceMode(*body)
	}
	if query.Has("set_presence") {
		return presenceMode(query.Get("set_presence"))
	}
	return "online", nil
}

func presenceMode(mode string) (string, error) {
	switch mode {
	case "online", "unavailable":
		return mode, nil
	case "offline":
		return "", nil
	default:
		return "", InvalidParam("presence")
	}
}

func (s *SyncRoutes) putPresence(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedAccountOwner(r, s.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	body, err := readSendBody(w, r, s.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var input struct {
		Mode   string `json:"presence"`
		Status string `json:"status_msg"`
	}
	if _, err := app.DecodeStrictJSON(body, &input, "presence", "status_msg"); err != nil || input.Mode == "" {
		WriteError(w, BadJSON("invalid presence"))
		return
	}
	mode, err := presenceMode(input.Mode)
	if err != nil {
		WriteError(w, err)
		return
	}
	if err := s.Presence.SetMatrixPresence(ctx, mode, input.Status, s.MaxTimeout); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			WriteError(w, &Error{Status: http.StatusConflict, Code: "M_UNKNOWN", Message: "presence request superseded"})
			return
		}
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

func presenceHash(facts *app.SyncRoomFacts) string {
	if facts == nil || len(facts.Presence) == 0 {
		return ""
	}
	h := sha256.New()
	for _, peer := range facts.Presence {
		// Relative age changes on every poll. Only the displayed status determines changes.
		_, _ = fmt.Fprintf(h, "%s %s %q\n", peer.Actor, peer.Mode, peer.Status)
	}
	return b64.EncodeToString(h.Sum(nil))
}

func (s *SyncRoutes) presenceEvents(facts *app.SyncRoomFacts, changed bool) []any {
	events := []any{}
	if changed && facts != nil {
		now := time.Now()
		events = make([]any, 0, len(facts.Presence))
		for _, peer := range facts.Presence {
			content := map[string]any{"presence": peer.Mode}
			if !peer.LastActive.IsZero() {
				content["last_active_ago"] = max(0, now.Sub(peer.LastActive).Milliseconds())
				content["currently_active"] = peer.Mode == "online"
			}
			if peer.Status != "" {
				content["status_msg"] = peer.Status
			}
			events = append(events, map[string]any{"type": "m.presence", "sender": s.IDs.User(peer.Actor), "content": content})
		}
	}
	return events
}
