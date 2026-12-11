package http_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type actorVerdicts struct{ asked []uuid.UUID }

func (v *actorVerdicts) FileOccurrenceAccess(ctx context.Context, _, _ uuid.UUID, _ app.FileAccessRequest) (app.FileOccurrenceVerdict, error) {
	v.asked = append(v.asked, app.ActorFrom(ctx).Effective)
	return app.FileOccurrenceVerdict{Readable: true}, nil
}

type actorGuard struct{ asked []string }

func (g *actorGuard) CheckPrivilege(ctx context.Context, subject, target uuid.UUID, privilege credential.Privilege) (bool, error) {
	if a := app.ActorFrom(ctx); a.Effective != subject || a.Requester != subject {
		return false, app.ErrActorUnbound
	}
	g.asked = append(g.asked, subject.String()+" "+target.String()+" "+privilege.String())
	return privilege == credential.PrivilegeUpdateContent(), nil
}

// CheckPrivileges answers a batch with no declared question: the evaluation binds the actor and asks nothing.
func (g *actorGuard) CheckPrivileges(ctx context.Context, subject uuid.UUID, targets []uuid.UUID, privileges []credential.Privilege) ([]bool, error) {
	if a := app.ActorFrom(ctx); a.Effective != subject || a.Requester != subject {
		return nil, app.ErrActorUnbound
	}
	if len(targets) != 1 || len(privileges) != 0 {
		return nil, errors.New("unexpected batch")
	}
	g.asked = append(g.asked, subject.String()+" "+targets[0].String()+" (none)")
	return nil, nil
}

// TestStatedActorChecks: /internal/authz/entity asks the ordinary verdict for exactly the stated actor, bound as requester and
// effective, and refuses a missing actor or privilege; an undeclared privilege is a denial from that verdict, not a
// refusal; /internal/authz/file also requires the actor; a stated actor sent together with a forwarded Cookie or
// Authorization is INVALID on both routes (one identity source per call).
func TestStatedActorChecks(t *testing.T) {
	verdicts, guard := &actorVerdicts{}, &actorGuard{}
	router := chi.NewRouter()
	pass := func(next http.Handler) http.Handler { return next }
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: verdicts}, pass)
	httpadapter.EntityCheckRoutes(router, &app.EntityAuthzCheckService{Guard: guard})
	post := func(path, body string, header ...string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		for i := 0; i+1 < len(header); i += 2 {
			request.Header.Set(header[i], header[i+1])
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	actor, document, file := uuid.New(), uuid.New(), uuid.New()

	response := post("/internal/authz/entity", `{"entity":"`+document.String()+`","privilege":"UPDATE_CONTENT","actor":"`+actor.String()+`"}`)
	require.Equal(t, http.StatusOK, response.Code)
	response = post("/internal/authz/entity", `{"entity":"`+document.String()+`","privilege":"UPDATE","actor":"`+actor.String()+`"}`)
	require.Equal(t, http.StatusForbidden, response.Code)
	response = post("/internal/authz/entity", `{"entity":"`+document.String()+`","privilege":"update-content","actor":"`+actor.String()+`"}`)
	require.Equal(t, http.StatusForbidden, response.Code, "an undeclared privilege is denied by the bound verdict")
	require.JSONEq(t, `{"code":"FORBIDDEN"}`, response.Body.String())
	require.Equal(t, []string{
		actor.String() + " " + document.String() + " UPDATE_CONTENT",
		actor.String() + " " + document.String() + " UPDATE",
		actor.String() + " " + document.String() + " (none)",
	}, guard.asked)

	response = post("/internal/authz/file", `{"file":"`+file.String()+`","actor":"`+actor.String()+`"}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, []uuid.UUID{actor}, verdicts.asked, "the file verdict is asked for the stated actor")

	for name, refused := range map[string]struct {
		path, body string
		header     []string
	}{
		"entity without actor":            {"/internal/authz/entity", `{"entity":"` + document.String() + `","privilege":"UPDATE"}`, nil},
		"entity with a nil actor":         {"/internal/authz/entity", `{"entity":"` + document.String() + `","privilege":"UPDATE","actor":"` + uuid.Nil.String() + `"}`, nil},
		"entity actor beside a cookie":    {"/internal/authz/entity", `{"entity":"` + document.String() + `","privilege":"UPDATE","actor":"` + actor.String() + `"}`, []string{"Cookie", "session=x"}},
		"file actor beside authorization": {"/internal/authz/file", `{"file":"` + file.String() + `","actor":"` + actor.String() + `"}`, []string{"Authorization", "Bearer x"}},
		"file without actor":              {"/internal/authz/file", `{"file":"` + file.String() + `"}`, nil},
		"file with a nil actor":           {"/internal/authz/file", `{"file":"` + file.String() + `","actor":"` + uuid.Nil.String() + `"}`, nil},
		"entity with an unknown key":      {"/internal/authz/entity", `{"entity":"` + document.String() + `","privilege":"UPDATE","actor":"` + actor.String() + `","x":1}`, nil},
		"entity without a privilege":      {"/internal/authz/entity", `{"entity":"` + document.String() + `","actor":"` + actor.String() + `"}`, nil},
		"entity with an empty privilege":  {"/internal/authz/entity", `{"entity":"` + document.String() + `","privilege":"","actor":"` + actor.String() + `"}`, nil},
	} {
		response := post(refused.path, refused.body, refused.header...)
		require.Equal(t, http.StatusBadRequest, response.Code, name)
		require.JSONEq(t, `{"code":"INVALID"}`, response.Body.String(), name)
	}
	require.Len(t, guard.asked, 3, "no refused call reaches a verdict")
}
