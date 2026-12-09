package matrixclient

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

type roomReadMarkerSource interface {
	ReadMatrixRoomMarkers(context.Context, []uuid.UUID, *string, bool) (map[uuid.UUID][]app.SyncStateRecord, error)
}

func (s *SyncRoutes) RoomReadMarkerRoutes(reader roomReadMarkerSource) func(chi.Router) {
	return func(r chi.Router) {
		r.Get("/v3/user/{userId}/rooms/{roomId}/account_data/m.fully_read", func(w http.ResponseWriter, r *http.Request) {
			s.fullyRead(w, r, reader)
		})
	}
}

func (s *SyncRoutes) fullyRead(w http.ResponseWriter, r *http.Request, reader roomReadMarkerSource) {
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
	records, err := reader.ReadMatrixRoomMarkers(ctx, []uuid.UUID{room}, nil, true)
	if err != nil {
		s.fail(w, "read room account data", err)
		return
	}
	if len(records[room]) == 0 {
		WriteError(w, NotFound("account data not found"))
		return
	}
	record, err := accountData(records[room][0])
	if err != nil {
		s.fail(w, "render room account data", err)
		return
	}
	WriteJSON(w, http.StatusOK, record["content"])
}
