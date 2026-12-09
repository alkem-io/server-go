package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type ConversationModerator interface {
	Update(context.Context, app.ConversationUpdate) (app.ConversationUpdateResult, error)
}

type ConversationModerationHandler struct {
	Conversations   ConversationModerator
	IDs             MatrixIDs
	Logger          *zap.Logger
	MaxRequestBytes int64
}

func (h *ConversationModerationHandler) Routes(r chi.Router) {
	const room = "/v3/rooms/{roomId}"
	rename := h.update(app.ConversationRename, "m.room.name")
	r.Put(room+"/state/m.room.name", rename)
	r.Put(room+"/state/m.room.name/", rename)
	avatar := h.update(app.ConversationAvatar, "m.room.avatar")
	r.Put(room+"/state/m.room.avatar", avatar)
	r.Put(room+"/state/m.room.avatar/", avatar)
	powerLevels := h.update(app.ConversationPowerLevels, "m.room.power_levels")
	r.Put(room+"/state/m.room.power_levels", powerLevels)
	r.Put(room+"/state/m.room.power_levels/", powerLevels)
	r.Post(room+"/invite", h.update(app.ConversationInvite, ""))
	r.Post(room+"/kick", h.update(app.ConversationKick, ""))
	r.Post(room+"/ban", h.update(app.ConversationBan, ""))
	r.Post(room+"/unban", h.update(app.ConversationUnban, ""))
}

func (h *ConversationModerationHandler) update(change app.ConversationChange, eventType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.applyUpdate(w, r, change, eventType)
	}
}

func (h *ConversationModerationHandler) applyUpdate(w http.ResponseWriter, r *http.Request, change app.ConversationChange, eventType string) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	room, err := h.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil || room == uuid.Nil {
		WriteError(w, InvalidParam("invalid room id"))
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	in := app.ConversationUpdate{Room: room, Change: change}
	if err := h.decodeUpdate(body, &in); err != nil {
		WriteError(w, err)
		return
	}
	state, err := h.Conversations.Update(ctx, in)
	if err != nil {
		WriteError(w, messageError(ctx, h.Logger, err))
		return
	}
	if eventType == "" {
		WriteJSON(w, http.StatusOK, struct{}{})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"event_id": h.stateUpdateID(room, eventType, state)})
}

func (h *ConversationModerationHandler) decodeUpdate(body []byte, in *app.ConversationUpdate) error {
	switch in.Change {
	case app.ConversationRename:
		var request struct {
			Name *string `json:"name"`
		}
		if _, err := app.DecodeStrictJSON(body, &request, "name"); err != nil || request.Name == nil {
			return BadJSON("invalid room name")
		}
		in.Name = *request.Name
	case app.ConversationAvatar:
		locator, err := h.IDs.roomAvatarContent(body)
		if err != nil {
			return err
		}
		if locator != uuid.Nil {
			in.Avatar = &locator
		}
	case app.ConversationPowerLevels:
		powers, err := h.IDs.decodePowerLevelContent(body)
		if err != nil {
			return err
		}
		in.Powers = powers
	default:
		var request struct {
			UserID string `json:"user_id"`
			Reason string `json:"reason"`
		}
		if fields, err := app.DecodeStrictJSON(body, &request, "user_id", "reason"); err != nil || string(fields["reason"]) == "null" {
			return BadJSON("invalid membership request")
		}
		target, err := h.IDs.ParseUser(request.UserID)
		if err != nil || target == uuid.Nil {
			return InvalidParam("invalid member id")
		}
		in.Target = target
	}
	return nil
}

func (m MatrixIDs) decodePowerLevelContent(body []byte) (app.RoomPowerLevels, error) {
	var content powerLevelContent
	_, err := app.DecodeStrictJSON(body, &content, "ban", "events", "events_default", "invite", "kick",
		"notifications", "redact", "state_default", "users", "users_default")
	if err != nil {
		return app.RoomPowerLevels{}, BadJSON("invalid room power levels")
	}
	roomNotification, ok := content.Notifications["room"]
	system := m.User(m.System)
	if !ok || len(content.Notifications) != 1 || content.Users[system] != 100 {
		return app.RoomPowerLevels{}, InvalidParam("room power policy is fixed")
	}
	users := make(map[uuid.UUID]int, len(content.Users)-1)
	for mxid, level := range content.Users {
		if mxid == system {
			continue
		}
		user, err := m.ParseUser(mxid)
		if err != nil || user == uuid.Nil {
			return app.RoomPowerLevels{}, InvalidParam("invalid power-level member id")
		}
		users[user] = level
	}
	return app.RoomPowerLevels{
		Users: users, UsersDefault: content.UsersDefault, Events: content.Events, EventsDefault: content.EventsDefault,
		StateDefault: content.StateDefault, Ban: content.Ban, Kick: content.Kick,
		Redact: content.Redact, Invite: content.Invite, NotifyRoom: roomNotification,
	}, nil
}

func (m MatrixIDs) roomAvatarContent(body []byte) (uuid.UUID, error) {
	var request struct {
		URL  string          `json:"url"`
		Info json.RawMessage `json:"info"`
	}
	if fields, err := app.DecodeStrictJSON(body, &request, "url", "info"); err != nil || string(fields["url"]) == "null" {
		return uuid.Nil, BadJSON("invalid room avatar")
	}
	if request.URL == "" {
		return uuid.Nil, nil
	}
	locator, err := m.ParseMedia(request.URL)
	if err != nil || locator == uuid.Nil {
		return uuid.Nil, InvalidParam("invalid room avatar URL")
	}
	return locator, nil
}

func (h *ConversationModerationHandler) stateUpdateID(room uuid.UUID, typ string, state app.ConversationUpdateResult) string {
	if typ == "m.room.power_levels" {
		return computedStateEventID(h.IDs.Room(room), h.IDs.powerLevelEvent(state.Powers))
	}
	computed := ComputedStateEvents{IDs: h.IDs}
	event := app.SyncStateEvent{Type: typ, Content: computed.Cleared(typ)}
	for _, value := range computed.stateEvents(state.RoomComputedState) {
		if value.Type == typ {
			event = value
			break
		}
	}
	return computedStateEventID(h.IDs.Room(room), event)
}
