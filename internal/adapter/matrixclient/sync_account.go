package matrixclient

import (
	"errors"
	"net/http"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// getAccountData serves GET /user/{userId}/account_data/{type} and its room-scoped form. Account data is the
// verified actor's own: another user's is forbidden, absent or undeclared data is M_NOT_FOUND, and a room the
// actor cannot read is forbidden while an unknown room is not found.
func (s *SyncRoutes) getAccountData(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	user, err := s.IDs.ParseUser(PathParam(r, "userId"))
	if err != nil || user != sess.ActorID {
		WriteError(w, Forbidden("cannot read another user's account data"))
		return
	}
	q := app.AccountDataQuery{Actor: sess.ActorID, WireType: PathParam(r, "type")}
	if raw := PathParam(r, "roomId"); raw != "" {
		room, err := s.IDs.ParseRoom(raw)
		if err != nil {
			WriteError(w, NotFound("room not found"))
			return
		}
		q.Room = &room
	}
	rec, err := s.Sync.AccountData(r.Context(), q)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, NotFound("account data not found"))
		return
	case errors.Is(err, domain.ErrForbidden):
		WriteError(w, Forbidden("not a readable room"))
		return
	case err != nil:
		s.fail(w, "account data", err)
		return
	}
	data, err := accountData(rec)
	if err != nil {
		s.fail(w, "account data render", err)
		return
	}
	WriteJSON(w, http.StatusOK, data["content"])
}
