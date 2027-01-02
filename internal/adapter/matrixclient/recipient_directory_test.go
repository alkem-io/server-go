package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type matrixDirectoryFixture struct {
	allowed bool
	rows    []app.DirectoryCursor
	faces   map[uuid.UUID]app.SyncProfile
	readErr error
	faceErr error
}

func (f matrixDirectoryFixture) WithReadScope(ctx context.Context, run func(context.Context) error) error {
	return run(ctx)
}

func (f matrixDirectoryFixture) DirectoryActors(_ context.Context, query app.DirectoryQuery) (bool, []app.DirectoryCursor, bool, error) {
	return f.allowed, f.rows[:min(query.First, len(f.rows))], len(f.rows) > query.First, f.readErr
}

func (f matrixDirectoryFixture) Profiles(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]app.SyncProfile, error) {
	return f.faces, f.faceErr
}

func TestMatrixRecipientDirectoryNarrowsResultsToReadableProfiles(t *testing.T) {
	ids := MatrixIDs{Server: "matrix.example"}
	viewer, visible, hidden, extra, avatar := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	fixture := matrixDirectoryFixture{
		allowed: true, rows: []app.DirectoryCursor{{ID: visible}, {ID: hidden}, {ID: extra}},
		faces: map[uuid.UUID]app.SyncProfile{visible: {DisplayName: "Visible", AvatarLocatorID: &avatar}},
	}
	query := `{"search_term":"visitor","limit":2}`
	router := chi.NewRouter()
	directory := &app.MatrixRecipientDirectory{Rows: &fixture, Profiles: &fixture}
	Mount(router, RouteGroup{
		Authenticate: func(next http.Handler) http.Handler { return next },
		Routes:       RecipientDirectoryRoutes(ids, directory, 128),
	})
	call := func(body string, authenticated bool, code int) string {
		t.Helper()
		ctx := t.Context()
		if authenticated {
			ctx = WithSession(ctx, Session{ActorID: viewer})
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/_matrix/client/v3/user_directory/search", strings.NewReader(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}

	call(query, false, http.StatusUnauthorized)
	call(strings.Repeat("x", 129), true, http.StatusRequestEntityTooLarge)
	call(`{"search_term":"visitor","unknown":true}`, true, http.StatusBadRequest)

	result := call(query, true, http.StatusOK)
	require.JSONEq(t, `{"limited":true,"results":[{"display_name":"Visible","user_id":"`+ids.User(visible)+`","avatar_url":"`+ids.Media(avatar)+`"}]}`, result)
	require.NotContains(t, result, ids.User(hidden))

	const maxPage = 500
	fixture.rows = make([]app.DirectoryCursor, maxPage+1)
	for i := range fixture.rows {
		id := uuid.New()
		fixture.rows[i] = app.DirectoryCursor{ID: id}
		fixture.faces[id] = app.SyncProfile{DisplayName: "Visitor"}
	}
	var page struct {
		Limited bool                `json:"limited"`
		Results []map[string]string `json:"results"`
	}
	result = call(`{"search_term":"visitor","limit":1000}`, true, http.StatusOK)
	require.NoError(t, json.Unmarshal([]byte(result), &page))
	require.True(t, page.Limited)
	require.Len(t, page.Results, maxPage)
	require.Equal(t, ids.User(fixture.rows[maxPage-1].ID), page.Results[maxPage-1]["user_id"])

	fixture.allowed = false
	require.Contains(t, call(query, true, http.StatusForbidden), "M_FORBIDDEN")
	fixture.allowed = true
	fixture.readErr = errors.New("directory unavailable")
	call(query, true, http.StatusInternalServerError)
	fixture.readErr = nil
	fixture.faceErr = errors.New("profiles unavailable")
	call(query, true, http.StatusInternalServerError)
}
