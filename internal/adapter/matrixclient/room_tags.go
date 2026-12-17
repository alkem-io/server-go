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
)

const roomTagType = "m.tag"

type MatrixRoomTags interface {
	ReadMatrixMutedRooms(context.Context) ([]uuid.UUID, error)
	ReadMatrixRoomTags(context.Context, uuid.UUID) (json.RawMessage, error)
	SetMatrixRoomTag(context.Context, uuid.UUID, string, *app.MatrixRoomTag) error
}

func (s *SyncRoutes) roomTagRoutes(r chi.Router) {
	const path = "/v3/user/{userId}/rooms/{roomId}/tags"
	r.Get(path, s.roomTag)
	r.Put(path+"/{tag}", s.roomTag)
	r.Delete(path+"/{tag}", s.roomTag)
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

func roomTagAccountData(value json.RawMessage) map[string]any {
	return map[string]any{"type": roomTagType, "content": value}
}

func hasClassicRoomChanges(rooms []app.ConversationSyncRoom, delivery *syncDelivery) bool {
	if delivery == nil {
		return false
	}
	if delivery.hasRoomChange(rooms) {
		return true
	}
	for _, room := range rooms {
		if room.TagData == nil {
			continue
		}
		sum := sha256.Sum256(room.TagData)
		hash := hex.EncodeToString(sum[:])
		if !slices.ContainsFunc(delivery.old[room.ID], func(key deliveredKey) bool {
			return key.Type == roomTagType && key.Hash == hash
		}) {
			return true
		}
	}
	return false
}
