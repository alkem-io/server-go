package http_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type checkVerdicts struct {
	verdict app.FileOccurrenceVerdict
	err     error
	asked   []uuid.UUID
}

func (c *checkVerdicts) FileOccurrenceAccess(_ context.Context, _, file uuid.UUID, _ app.FileAccessRequest) (app.FileOccurrenceVerdict, error) {
	c.asked = append(c.asked, file)
	return c.verdict, c.err
}

func checkRouter(verdicts *checkVerdicts) chi.Router {
	router := chi.NewRouter()
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: verdicts}, func(next http.Handler) http.Handler { return next })
	return router
}

func postCheck(t *testing.T, router http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body)))
	return response
}

// TestFileCheckAnswersTheFileVerdict: /internal/authz/file asks the file verdict and nothing else (one route per kind, no lookup of what an id is) and answers allowed, refused, an ambiguous occurrence or an unanswered
// verdict by its named code.
func TestFileCheckAnswersTheFileVerdict(t *testing.T) {
	verdicts := &checkVerdicts{verdict: app.FileOccurrenceVerdict{Readable: true}}
	router := checkRouter(verdicts)
	file, owner, actor := uuid.New(), uuid.New(), uuid.New()

	response := postCheck(t, router, "/internal/authz/file", `{"actor":"`+actor.String()+`","file":"`+file.String()+`"}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, `{"allowed":true}`, response.Body.String())
	verdicts.verdict = app.FileOccurrenceVerdict{Readable: true, OwnerReadable: true, Matches: 2}
	response = postCheck(t, router, "/internal/authz/file", `{"actor":"`+actor.String()+`","file":"`+file.String()+`","occurrence":{"owner":"`+owner.String()+`","slot":"attachment"}}`)
	require.Equal(t, http.StatusConflict, response.Code)
	require.JSONEq(t, `{"code":"AMBIGUOUS_OCCURRENCE"}`, response.Body.String())
	verdicts.verdict = app.FileOccurrenceVerdict{}
	response = postCheck(t, router, "/internal/authz/file", `{"actor":"`+actor.String()+`","file":"`+uuid.NewString()+`"}`)
	require.Equal(t, http.StatusForbidden, response.Code, "an absent file is the file verdict's masked refusal")
	require.JSONEq(t, `{"code":"FORBIDDEN"}`, response.Body.String())
	verdicts.err = domain.ErrUnavailable
	response = postCheck(t, router, "/internal/authz/file", `{"actor":"`+actor.String()+`","file":"`+file.String()+`"}`)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.JSONEq(t, `{"code":"UNAVAILABLE"}`, response.Body.String())
	require.Len(t, verdicts.asked, 4)
}

// TestAuthzCheckRefusesUnknownBodyKeys: the file check's body is exactly {file, actor, occurrence?{owner, slot}}; a privilege, an entity
// or any other unknown key is the named INVALID refusal before any verdict.
func TestAuthzCheckRefusesUnknownBodyKeys(t *testing.T) {
	verdicts := &checkVerdicts{}
	router := checkRouter(verdicts)
	id, actor := uuid.NewString(), uuid.NewString()
	for name, request := range map[string]struct{ path, body string }{
		"file: unknown key":            {"/internal/authz/file", `{"actor":"` + actor + `","file":"` + id + `","extra":1}`},
		"file: unknown occurrence key": {"/internal/authz/file", `{"actor":"` + actor + `","file":"` + id + `","occurrence":{"owner":"` + uuid.NewString() + `","extra":1}}`},
		"file: a privilege":            {"/internal/authz/file", `{"actor":"` + actor + `","file":"` + id + `","privilege":"READ"}`},
		"file: an entity":              {"/internal/authz/file", `{"entity":"` + id + `"}`},
		"file: no file":                {"/internal/authz/file", `{}`},
		"file: partial occurrence":     {"/internal/authz/file", `{"actor":"` + actor + `","file":"` + id + `","occurrence":{"owner":"` + uuid.NewString() + `"}}`},
		"file: not an object":          {"/internal/authz/file", `[]`},
	} {
		t.Run(name, func(t *testing.T) {
			response := postCheck(t, router, request.path, request.body)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.JSONEq(t, `{"code":"INVALID"}`, response.Body.String())
		})
	}
	require.Empty(t, verdicts.asked)
}
