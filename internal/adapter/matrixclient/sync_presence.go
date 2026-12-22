package matrixclient

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const (
	presenceStatusPath = "/v3/presence/{userId}/status"
	// presenceExtension is MSC4559's unstable key for the sliding sync presence extension, as ruma's unstable-msc4559
	// feature names it. It becomes "presence" when the proposal is accepted.
	presenceExtension = "org.continuwuity.presence_v2.msc4559.presence"
	// presenceStatusField is MSC4532's unstable name for the status object.
	presenceStatusField = "org.continuwuity.presence_v2.msc4532.status"
)

type MatrixPresenceStore interface {
	SetMatrixPresence(context.Context, string, string, time.Duration) error
	MatrixPresenceVisible(context.Context, uuid.UUID) (bool, error)
	ReadMatrixPresence(context.Context, []uuid.UUID, time.Duration) ([]app.MatrixPresence, error)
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

// presenceMode maps a requested state to a stored mode, with MSC4532's states as ruma's as_legacy_state maps them. Any
// other state is refused, as Synapse does.
func presenceMode(mode string) (string, error) {
	switch mode {
	case "online", "org.continuwuity.presence_v2.msc4532.active":
		return "online", nil
	case "unavailable", "org.continuwuity.presence_v2.msc4532.idle", "org.continuwuity.presence_v2.msc4532.busy":
		return "unavailable", nil
	case "offline":
		return "", nil
	default:
		return "", InvalidParam("presence")
	}
}

func (s *SyncRoutes) getPresence(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	actor, err := s.IDs.ParseUser(PathParam(r, "userId"))
	if err != nil {
		WriteError(w, InvalidParam("user ID"))
		return
	}
	if actor != sess.ActorID {
		visible, err := s.Presence.MatrixPresenceVisible(r.Context(), actor)
		if err != nil {
			s.fail(w, "read presence access", err)
			return
		}
		if !visible {
			WriteError(w, Forbidden("You are not allowed to see their presence."))
			return
		}
	}
	states, err := s.Presence.ReadMatrixPresence(r.Context(), []uuid.UUID{actor}, s.MaxTimeout)
	if err != nil {
		s.fail(w, "read presence", err)
		return
	}
	WriteJSON(w, http.StatusOK, presenceStatus(states[0], time.Now()))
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
		Mode   string  `json:"presence"`
		Text   *string `json:"status_msg"`
		Status struct {
			Text string `json:"msg"`
		} `json:"org.continuwuity.presence_v2.msc4532.status"`
	}
	if _, err := app.DecodeStrictJSON(body, &input, "presence", "status_msg", presenceStatusField); err != nil || input.Mode == "" {
		WriteError(w, BadJSON("invalid presence"))
		return
	}
	text := input.Status.Text
	if input.Text != nil {
		text = *input.Text
	}
	mode, err := presenceMode(input.Mode)
	if err != nil {
		WriteError(w, err)
		return
	}
	if err := s.Presence.SetMatrixPresence(ctx, mode, text, s.MaxTimeout); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			WriteError(w, &Error{Status: http.StatusConflict, Code: "M_UNKNOWN", Message: "presence request superseded"})
			return
		}
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

func classicPresence(page app.ConversationSyncPage) []app.MatrixPresence {
	if page.RoomFacts == nil {
		return nil
	}
	return page.RoomFacts.Presence
}

// presenceSince returns the actors whose presence differs from what the position says the connection was sent, and the
// next position. The position keeps a short mark per actor sent as present, also for actors the connection no longer
// sees, as MSC4559 requires: no state is sent twice, and an actor seen again is sent only a change. Refresh sends
// everyone, offline actors included, as a first classic sync does.
func presenceSince(peers []app.MatrixPresence, position string, refresh bool) ([]app.MatrixPresence, string) {
	marks := make(map[string]string)
	for _, entry := range strings.Split(position, ",") {
		if key, mark, ok := strings.Cut(entry, ":"); ok {
			marks[key] = mark
		}
	}
	var changed []app.MatrixPresence
	for _, peer := range peers {
		actor := sha256.Sum256(peer.Actor[:])
		key, mark := b64.EncodeToString(actor[:6]), presenceMark(peer)
		if refresh || marks[key] != mark {
			changed = append(changed, peer)
		}
		marks[key] = mark
		if mark == "" {
			delete(marks, key)
		}
	}
	entries := make([]string, 0, len(marks))
	for key, mark := range marks {
		entries = append(entries, key+":"+mark)
	}
	slices.Sort(entries)
	return changed, strings.Join(entries, ",")
}

// presenceMark is short, as a position carries one per actor: nothing for offline, else the mode's first letter and four
// characters of a hash of the status text.
func presenceMark(peer app.MatrixPresence) string {
	switch {
	case peer.Mode == "offline":
		return ""
	case peer.Status == "":
		return peer.Mode[:1]
	}
	text := sha256.Sum256([]byte(peer.Status))
	return peer.Mode[:1] + b64.EncodeToString(text[:3])
}

// classicPresenceEvents renders classic sync's m.presence events.
func (s *SyncRoutes) classicPresenceEvents(peers []app.MatrixPresence) []any {
	events, now := make([]any, 0, len(peers)), time.Now()
	for _, peer := range peers {
		events = append(events, map[string]any{"type": "m.presence", "sender": s.IDs.User(peer.Actor), "content": presenceContent(peer, now)})
	}
	return events
}

// presenceUpdates renders MSC4559's extension response: defaults, offline and an empty status, are left out. The states
// are the specification's, not MSC4532's, which /versions does not advertise.
func (s *SyncRoutes) presenceUpdates(peers []app.MatrixPresence) map[string]any {
	updates := make(map[string]any, len(peers))
	for _, peer := range peers {
		update := map[string]any{}
		if peer.Mode != "offline" {
			update["presence"] = peer.Mode
		}
		if peer.Status != "" {
			update["status"] = map[string]string{"msg": peer.Status}
		}
		updates[s.IDs.User(peer.Actor)] = update
	}
	return map[string]any{"user_ids": updates}
}

func presenceContent(peer app.MatrixPresence, now time.Time) map[string]any {
	content := map[string]any{"presence": peer.Mode}
	if !peer.LastActive.IsZero() {
		content["last_active_ago"] = max(0, now.Sub(peer.LastActive).Milliseconds())
		content["currently_active"] = peer.Mode == "online"
	}
	if peer.Status != "" {
		content["status_msg"] = peer.Status
	}
	return content
}

// presenceStatus is GET's answer: the spec's fields and MSC4532's status object, which ruma reads with its unstable-msc4532
// feature in place of status_msg.
func presenceStatus(peer app.MatrixPresence, now time.Time) map[string]any {
	content := presenceContent(peer, now)
	if peer.Status != "" {
		content[presenceStatusField] = map[string]string{"msg": peer.Status}
	}
	return content
}
