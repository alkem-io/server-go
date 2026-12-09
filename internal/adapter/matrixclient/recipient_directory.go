package matrixclient

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/alkem-io/server-go/internal/app"
)

func RecipientDirectoryRoutes(ids MatrixIDs, directory *app.MatrixRecipientDirectory, maxRequestBytes int64) func(chi.Router) {
	return func(r chi.Router) {
		r.Post("/v3/user_directory/search", func(w http.ResponseWriter, r *http.Request) {
			session, ok := SessionFrom(r.Context())
			if !ok {
				WriteError(w, UnknownToken(false))
				return
			}
			raw, err := readSendBody(w, r, maxRequestBytes)
			if err != nil {
				WriteError(w, err)
				return
			}
			query := struct {
				Term  *string `json:"search_term"`
				Limit int32   `json:"limit"`
			}{Limit: 10}
			if _, err := app.DecodeStrictJSON(raw, &query, "search_term", "limit"); err != nil || query.Term == nil {
				WriteError(w, BadJSON("invalid directory query"))
				return
			}
			profiles, limited, err := directory.Search(r.Context(), session.ActorID, *query.Term, query.Limit)
			if err != nil {
				WriteError(w, err)
				return
			}
			rows := make([]map[string]string, 0, len(profiles))
			for _, rec := range profiles {
				row := map[string]string{"user_id": ids.User(rec.Actor), "display_name": rec.Profile.DisplayName}
				if rec.Profile.AvatarLocatorID != nil {
					row["avatar_url"] = ids.Media(*rec.Profile.AvatarLocatorID)
				}
				rows = append(rows, row)
			}
			WriteJSON(w, http.StatusOK, map[string]any{"limited": limited, "results": rows})
		})
	}
}
