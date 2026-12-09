package matrixclient

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func ProfileRoutes(ids MatrixIDs, profiles app.NativeSyncProfiles, logger *zap.Logger) func(chi.Router) {
	return func(r chi.Router) {
		r.Get("/v3/profile/{userId}", func(w http.ResponseWriter, r *http.Request) {
			session, ok := SessionFrom(r.Context())
			if !ok {
				WriteError(w, UnknownToken(false))
				return
			}
			target, err := ids.ParseUser(PathParam(r, "userId"))
			if err != nil || target == uuid.Nil {
				WriteError(w, NotFound("profile not found"))
				return
			}
			visible, err := profiles.Profiles(r.Context(), session.ActorID, []uuid.UUID{target})
			switch {
			case errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrNotFound):
				WriteError(w, NotFound("profile not found"))
				return
			case err != nil:
				logger.Error("read Matrix profile", zap.Stringer("actorId", target), zap.Error(err))
				WriteError(w, err)
				return
			}
			profile, ok := visible[target]
			if !ok {
				WriteError(w, NotFound("profile not found"))
				return
			}
			response := map[string]string{}
			if profile.DisplayName != "" {
				response["displayname"] = profile.DisplayName
			}
			if profile.AvatarLocatorID != nil {
				response["avatar_url"] = ids.Media(*profile.AvatarLocatorID)
			}
			WriteJSON(w, http.StatusOK, response)
		})
	}
}
