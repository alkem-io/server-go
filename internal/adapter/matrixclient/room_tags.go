package matrixclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

const (
	roomTagType      = "m.tag"
	markedUnreadType = "m.marked_unread"
)

type MatrixRoomTags interface {
	// ReadMatrixPushState is what the reader's push rules are made of: its muted, mentions-only and all-messages rooms
	// and its account-level settings (#375), on a page's MutedRooms, MentionsOnlyRooms, AllMessagesRooms and PushSettings.
	ReadMatrixPushState(context.Context) (app.ConversationSyncPage, error)
	// ChangeMatrixPushSettings applies change to the reader's account-level push settings and wakes its syncs.
	ChangeMatrixPushSettings(ctx context.Context, change func(*kind.PushSettings) error) error
	ReadMatrixRoomTags(context.Context, uuid.UUID) (json.RawMessage, error)
	SetMatrixRoomTag(context.Context, uuid.UUID, string, *app.MatrixRoomTag) error
	ReadMatrixMarkedUnread(context.Context, uuid.UUID) (json.RawMessage, error)
	SetMatrixMarkedUnread(context.Context, uuid.UUID, json.RawMessage) error
}

func (s *SyncRoutes) roomTagRoutes(r chi.Router) {
	const path = "/v3/user/{userId}/rooms/{roomId}/tags"
	r.Get(path, s.roomTag)
	r.Put(path+"/{tag}", s.roomTag)
	r.Delete(path+"/{tag}", s.roomTag)
	const marked = "/v3/user/{userId}/rooms/{roomId}/account_data/" + markedUnreadType
	r.Get(marked, s.markedUnread)
	r.Put(marked, s.markedUnread)
}

// markedUnread serves the reader's m.marked_unread room account data (Matrix v1.12), {"unread": bool}: a manual
// "mark as unread" that the reader's clients share. It is kept and delivered beside the room's tags.
func (s *SyncRoutes) markedUnread(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedAccountOwner(r, s.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		WriteError(w, InvalidParam("room ID"))
		return
	}
	var value json.RawMessage
	if r.Method == http.MethodGet {
		value, err = s.RoomTags.ReadMatrixMarkedUnread(ctx, room)
		if err == nil && value == nil {
			err = NotFound("account data not found")
		}
	} else if value, err = readSendBody(w, r, s.MaxRequestBytes); err == nil {
		err = s.RoomTags.SetMatrixMarkedUnread(ctx, room, value)
		value = json.RawMessage(`{}`)
	}
	if err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, value)
}

func (s *SyncRoutes) roomTag(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedAccountOwner(r, s.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		WriteError(w, InvalidParam("room ID"))
		return
	}
	if r.Method == http.MethodGet {
		value, err := s.RoomTags.ReadMatrixRoomTags(ctx, room)
		if err != nil {
			WriteError(w, messageError(ctx, s.Logger, err))
			return
		}
		WriteJSON(w, http.StatusOK, value)
		return
	}
	tag := PathParam(r, "tag")
	if len(tag) == 0 || len(tag) > 255 {
		WriteError(w, InvalidParam("tag name must contain between 1 and 255 bytes"))
		return
	}
	if slices.Contains(app.MatrixNotificationTags, tag) { // a room's notification level is set as its push rule (#453)
		WriteError(w, InvalidParam("tag "+tag+" is set through the room's push rule"))
		return
	}
	value, err := parseRoomTag(w, r, s.MaxRequestBytes)
	if err == nil {
		err = s.RoomTags.SetMatrixRoomTag(ctx, room, tag, value)
	}
	if err != nil && (r.Method != http.MethodDelete || !errors.Is(err, domain.ErrNotFound)) {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

func parseRoomTag(w http.ResponseWriter, r *http.Request, maxBytes int64) (*app.MatrixRoomTag, error) {
	if r.Method == http.MethodDelete {
		return nil, nil
	}
	raw, err := readSendBody(w, r, maxBytes)
	if err != nil {
		return nil, err
	}
	value := &app.MatrixRoomTag{}
	fields, err := app.DecodeStrictJSON(raw, value, "order")
	if err != nil {
		return nil, BadJSON("invalid tag")
	}
	if _, present := fields["order"]; present && (value.Order == nil || *value.Order < 0 || *value.Order > 1) {
		return nil, InvalidParam("tag order must be between 0 and 1")
	}
	return value, nil
}

// roomAccountData renders a room's tags or marked-unread flag as a room account data event.
func roomAccountData(event app.SyncStateEvent) map[string]any {
	return map[string]any{"type": event.Type, "content": event.Content}
}

func hasClassicRoomChanges(rooms []app.ConversationSyncRoom, delivery *syncDelivery) bool {
	if delivery == nil {
		return false
	}
	if delivery.hasRoomChange(rooms) {
		return true
	}
	for _, room := range rooms {
		for _, data := range roomAccountEvents(room) {
			sum := sha256.Sum256(data.Content)
			hash := hex.EncodeToString(sum[:])
			if !slices.ContainsFunc(delivery.old[room.ID], func(key deliveredKey) bool {
				return key.Type == data.Type && key.Hash == hash
			}) {
				return true
			}
		}
	}
	return false
}

// roomAccountEvents are the reader's room account data that ride with the room's state for delivery: its tags and its
// marked-unread flag, each when set.
func roomAccountEvents(room app.ConversationSyncRoom) []app.SyncStateEvent {
	var events []app.SyncStateEvent
	if room.TagData != nil {
		events = append(events, app.SyncStateEvent{Type: roomTagType, Content: room.TagData})
	}
	if room.MarkedUnread != nil {
		events = append(events, app.SyncStateEvent{Type: markedUnreadType, Content: room.MarkedUnread})
	}
	return events
}
