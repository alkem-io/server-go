package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type ConversationCreator interface {
	CreateConversation(context.Context, app.CreateConversationInput) (uuid.UUID, error)
}

type CreateRoomHandler struct {
	Conversations   ConversationCreator
	IDs             MatrixIDs
	Logger          *zap.Logger
	MaxRequestBytes int64
}

func (h *CreateRoomHandler) Routes(r chi.Router) {
	r.Post("/v3/createRoom", h.createRoom)
}

func (h *CreateRoomHandler) createRoom(w http.ResponseWriter, r *http.Request) {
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
	in, err := h.IDs.createRoomInput(session.ActorID, body)
	if err != nil {
		WriteError(w, err)
		return
	}
	room, err := h.Conversations.CreateConversation(ctx, in)
	if err != nil {
		if in.Direct && errors.Is(err, domain.ErrConflict) {
			err = Forbidden("direct conversation already exists")
		}
		WriteError(w, messageError(ctx, h.Logger, err))
		return
	}
	if room == uuid.Nil {
		WriteError(w, Unavailable(authRetryAfter))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"room_id": h.IDs.Room(room)})
}

func (m MatrixIDs) createRoomInput(creator uuid.UUID, body []byte) (app.CreateConversationInput, error) {
	var wire struct {
		OnBehalfOf   *uuid.UUID                 `json:"onBehalfOf"`
		Direct       bool                       `json:"is_direct"`
		Invite       []string                   `json:"invite"`
		Invite3PID   []json.RawMessage          `json:"invite_3pid"`
		Name         string                     `json:"name"`
		Topic        string                     `json:"topic"`
		Preset       string                     `json:"preset"`
		Visibility   string                     `json:"visibility"`
		InitialState []json.RawMessage          `json:"initial_state"`
		PowerLevels  map[string]json.RawMessage `json:"power_level_content_override"` // Shape only. Core assigns powers.
	}
	in := app.CreateConversationInput{}
	fields, err := app.DecodeStrictJSON(body, &wire, "is_direct", "invite", "invite_3pid", "name", "topic", "preset", "visibility", "creation_content", "initial_state", "power_level_content_override", "onBehalfOf")
	if err != nil {
		return in, BadJSON("invalid room creation request")
	}
	for _, value := range fields {
		if string(value) == "null" {
			return in, BadJSON("null room creation field")
		}
	}
	if len(wire.Invite3PID) != 0 {
		return in, Forbidden("third-party invites are unsupported")
	}
	if err := validateRoomCreationPolicy(wire.Direct, wire.Preset, wire.Visibility, fields); err != nil {
		return in, err
	}
	if wire.OnBehalfOf != nil {
		creator = *wire.OnBehalfOf
	}
	in.OnBehalfOf = wire.OnBehalfOf
	invitees, err := m.createRoomInvitees(creator, wire.Direct, wire.Invite)
	if err != nil {
		return in, err
	}
	avatar, err := m.createRoomState(wire.InitialState)
	if err != nil {
		return in, err
	}
	in.Direct, in.Invitees = wire.Direct, invitees
	if !in.Direct {
		if n := utf8.RuneCountInString(strings.TrimSpace(wire.Name)); n > 128 || n > 0 && n < 3 {
			return in, InvalidParam(fmt.Sprintf("a group name is 3 to 128 characters, this one has %d", n))
		}
		in.Name, in.Topic, in.AvatarLocator = wire.Name, wire.Topic, avatar
	}
	return in, nil
}

func (m MatrixIDs) createRoomInvitees(creator uuid.UUID, direct bool, users []string) ([]uuid.UUID, error) {
	if creator == uuid.Nil {
		return nil, InvalidParam("invalid acting actor")
	}
	switch {
	case len(users) == 0:
		return nil, InvalidParam("the room invites no one")
	case direct && len(users) != 1:
		return nil, InvalidParam(fmt.Sprintf("a direct room invites exactly one person, the request invites %d", len(users)))
	case len(users) >= app.MaxConversationMembers:
		return nil, InvalidParam(fmt.Sprintf("a group holds at most %d people, the request names %d", app.MaxConversationMembers, len(users)+1))
	}
	invitees := make([]uuid.UUID, 0, len(users))
	seen := map[uuid.UUID]bool{creator: true}
	for _, user := range users {
		id, err := m.ParseUser(user)
		if err != nil || id == uuid.Nil || seen[id] {
			return nil, InvalidParam("invalid invited actor")
		}
		seen[id] = true
		invitees = append(invitees, id)
	}
	return invitees, nil
}

func validateRoomCreationPolicy(direct bool, preset, visibility string, fields map[string]json.RawMessage) error {
	expectedPreset := "private_chat"
	if direct {
		expectedPreset = "trusted_private_chat"
	}
	if fields["preset"] != nil && preset != expectedPreset ||
		fields["visibility"] != nil && visibility != "private" {
		return Forbidden("unsupported room creation policy")
	}
	if raw := fields["creation_content"]; raw != nil {
		var creation map[string]bool
		content, err := app.DecodeStrictJSON(raw, &creation, "m.federate")
		if err != nil || content["m.federate"] != nil && string(content["m.federate"]) != "false" {
			return Forbidden("unsupported room creation content")
		}
	}
	return nil
}

func (m MatrixIDs) createRoomState(events []json.RawMessage) (uuid.UUID, error) {
	var avatar uuid.UUID
	seen := make(map[string]bool)
	for _, raw := range events {
		var event struct {
			Type     string          `json:"type"`
			StateKey string          `json:"state_key"`
			Content  json.RawMessage `json:"content"`
		}
		fields, err := app.DecodeStrictJSON(raw, &event, "type", "state_key", "content")
		if err != nil || event.StateKey != "" || string(fields["state_key"]) == "null" || seen[event.Type] {
			return uuid.Nil, Forbidden("unsupported initial room state")
		}
		seen[event.Type] = true
		key, want := "", ""
		switch event.Type {
		case "m.room.guest_access":
			key, want = "guest_access", "can_join"
		case "m.room.history_visibility":
			key, want = "history_visibility", "invited"
		case "m.room.encryption":
			return uuid.Nil, Forbidden("Encrypted rooms are not supported. Start new direct chats on the web.")
		case "m.room.avatar":
			avatar, err = m.roomAvatarContent(event.Content)
			if err != nil {
				return uuid.Nil, err
			}
			continue
		default:
			return uuid.Nil, Forbidden("unsupported initial room state")
		}
		var content map[string]string
		if _, err := app.DecodeStrictJSON(event.Content, &content, key); err != nil || content[key] != want {
			return uuid.Nil, Forbidden("unsupported initial room state content")
		}
	}
	return avatar, nil
}
