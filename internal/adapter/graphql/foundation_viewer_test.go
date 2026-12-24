package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type viewerDocumentRepository struct {
	headers app.BootDocument
	err     error
	actors  []app.ActorContext
	queries []app.SubtreeQuery
}

func (r *viewerDocumentRepository) HubHostID(context.Context, string) (*uuid.UUID, error) {
	return nil, nil
}

func (r *viewerDocumentRepository) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r *viewerDocumentRepository) ResolveStanding(context.Context, app.BootDocument, app.SpaceSelection) error {
	return domain.ErrUnavailable
}

func (r *viewerDocumentRepository) ReadSubtreePage(ctx context.Context, query app.SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*app.SubtreeListing, error) {
	r.actors, r.queries = append(r.actors, app.ActorFrom(ctx)), append(r.queries, query)
	return &app.SubtreeListing{Headers: r.headers}, r.err
}

func viewerDocumentRequest(t *testing.T, repository *viewerDocumentRepository, actor app.ActorContext) map[string]any {
	t.Helper()
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers:  &resolver.Resolver{Svc: &app.Services{Viewer: &app.ViewerService{Reader: repository}}},
		Directives: resolver.Directives(),
	})
	server := graphadapter.NewServer(executable, false, false)
	payload := []byte(`{"query":"{viewer{id actor{id actorType url about{displayName tagline} settings notificationPrefs} session{authenticated issuedAt fresh authMethods} language homeSpace{id url}}}"}`)
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/api/private/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func TestFoundationViewerHTTPKeepsAdmittedActorAndRequesterSession(t *testing.T) {
	t.Parallel()
	requester, subject, parentID, homeID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	name, handle, parentHandle, homeHandle := "Organization", "organization", "community", "home"
	kind, status, order := "space", "active", int32(0)
	issued := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	actor := app.ActorContext{Requester: requester, Effective: subject, Authentication: app.SessionInfo{
		Authenticated: true, IssuedAt: &issued, Fresh: true, AuthMethods: []string{"pwd"},
	}}
	parent := &app.NodeHeader{ID: parentID, Type: "space", Handle: &parentHandle,
		URLParts: []string{parentHandle}, URLRoot: true}
	home := &app.NodeHeader{ID: homeID, Type: "space", ParentID: &parentID, Handle: &homeHandle,
		URLParts: []string{"challenges", homeHandle},
		Kind:     &kind, Status: &status, SortOrder: &order, Privileges: []string{"READ"},
		Details: app.NodeDetails{ReadMetaFields: []string{"id", "url"}}}
	face := &app.NodeHeader{ID: subject, Type: "organization", Handle: &handle, DisplayName: &name, Privileges: []string{"READ_META"},
		URLParts: []string{"organization", handle}, URLRoot: true,
		Details: app.NodeDetails{IsActor: true, HomeSpaceID: &homeID,
			ReadFieldVerdicts: map[string]bool{"url": true, "settings": true, "notificationPrefs": true},
			Settings:          map[string]any{"language": "bg"}, NotificationPrefs: map[string]any{"email": false}}}
	repository := &viewerDocumentRepository{headers: app.BootDocument{subject: face, parentID: parent, homeID: home}}
	result := viewerDocumentRequest(t, repository, actor)
	require.NotContains(t, result, "errors")
	require.Equal(t, []app.ActorContext{actor}, repository.actors, "the document is read once under the admitted effective identity")
	require.Equal(t, []app.SubtreeQuery{{Actors: []uuid.UUID{subject}, Viewer: true, Selection: app.SpaceSelection{Fields: []string{"id", "url"}, Can: []string{},
		ActorFields: []string{"about", "actorType", "displayName", "id", "notificationPrefs", "settings", "settings.home_space.id", "tagline", "url"}}}},
		repository.queries, "one actor face: the selected Actor and About fields, the settings and the home reference")
	data, err := json.Marshal(result["data"])
	require.NoError(t, err)
	require.JSONEq(t, `{"viewer":{"id":"`+subject.String()+`","actor":{"id":"`+subject.String()+`","actorType":"organization","url":"/organization/organization","about":{"displayName":"Organization","tagline":null},"settings":{"language":"bg"},"notificationPrefs":{"email":false}},"session":{"authenticated":true,"issuedAt":"2026-11-01T12:00:00Z","fresh":true,"authMethods":["pwd"]},"language":"bg","homeSpace":{"id":"`+homeID.String()+`","url":"/community/challenges/home"}}}`, string(data))
	requestContext := result["extensions"].(map[string]any)["requestContext"].(map[string]any)
	require.Equal(t, requester.String(), requestContext["requester"])
	require.Equal(t, subject.String(), requestContext["effective"])
}

func TestFoundationViewerHTTPAnonymousAndGuestAreDifferent(t *testing.T) {
	t.Parallel()
	guest := uuid.New()
	for _, tc := range []struct {
		name  string
		actor app.ActorContext
		id    uuid.UUID
		reads int
	}{
		{name: "explicit anonymous", actor: app.ActorContext{Anonymous: true}},
		{name: "real guest", actor: app.ActorContext{Requester: guest, Effective: guest, Authentication: app.SessionInfo{Authenticated: true}}, id: guest, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository := &viewerDocumentRepository{headers: app.BootDocument{guest: {ID: guest, Type: "guest", Privileges: []string{"READ_META"},
				Details: app.NodeDetails{IsActor: true, ReadFieldVerdicts: map[string]bool{}}}}}
			result := viewerDocumentRequest(t, repository, tc.actor)
			require.NotContains(t, result, "errors")
			require.Len(t, repository.actors, tc.reads)
			viewer := result["data"].(map[string]any)["viewer"].(map[string]any)
			require.Equal(t, tc.id.String(), viewer["id"])
			require.NotContains(t, viewer, "settings")
			require.Nil(t, viewer["language"])
			require.Nil(t, viewer["homeSpace"])
			if tc.actor.Anonymous {
				require.Nil(t, viewer["actor"])
			} else {
				require.Equal(t, "guest", viewer["actor"].(map[string]any)["actorType"])
			}
			session := viewer["session"].(map[string]any)
			require.Equal(t, tc.actor.Authentication.Authenticated, session["authenticated"])
			require.Equal(t, []any{}, session["authMethods"])
		})
	}
}

func TestFoundationViewerHTTPRefusalNeverReturnsEmptyPreferences(t *testing.T) {
	t.Parallel()
	actorID := uuid.New()
	actor := app.ActorContext{Requester: actorID, Effective: actorID}
	for _, tc := range []struct {
		err  error
		code string
	}{
		{domain.ErrUnavailable, "UNAVAILABLE"},
		{domain.ErrForbidden, "FORBIDDEN"},
		{app.ErrUnsupportedNodeType, "UNSUPPORTED_NODE_TYPE"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			repository := &viewerDocumentRepository{err: tc.err}
			result := viewerDocumentRequest(t, repository, actor)
			require.Len(t, repository.actors, 1)
			require.Nil(t, result["data"])
			errors := result["errors"].([]any)
			require.Len(t, errors, 1)
			require.Equal(t, tc.code, errors[0].(map[string]any)["extensions"].(map[string]any)["code"])
		})
	}
}

func TestFoundationViewerHTTPUsesTheActorURLVerdict(t *testing.T) {
	t.Parallel()
	for _, fixture := range []struct {
		kind  string
		parts []string
		url   string
	}{
		{"user", []string{"user", "retained-handle"}, "/user/retained-handle"},
		{"organization", []string{"organization", "retained-handle"}, "/organization/retained-handle"},
		{"virtual_contributor", []string{"vc", "retained-handle"}, "/vc/retained-handle"},
		{"space", []string{"retained-handle"}, "/retained-handle"},
	} {
		for _, permission := range []struct {
			name    string
			allowed bool
		}{
			{name: "denied"},
			{name: "allowed", allowed: true},
		} {
			t.Run(fixture.kind+"/"+permission.name, func(t *testing.T) {
				id := uuid.New()
				handle, name := "retained-handle", "Visible face"
				header := &app.NodeHeader{ID: id, Type: fixture.kind, Handle: &handle, DisplayName: &name, Privileges: []string{"READ_META"},
					URLParts: fixture.parts, URLRoot: true,
					Details: app.NodeDetails{IsActor: true, HandlePolicy: "minted", ReadFieldVerdicts: map[string]bool{"url": permission.allowed}}}
				repository := &viewerDocumentRepository{headers: app.BootDocument{id: header}}
				result := viewerDocumentRequest(t, repository, app.ActorContext{Requester: id, Effective: id})
				require.NotContains(t, result, "errors")
				actor := result["data"].(map[string]any)["viewer"].(map[string]any)["actor"].(map[string]any)
				if permission.allowed {
					require.Equal(t, fixture.url, actor["url"])
				} else {
					require.Nil(t, actor["url"], "a retained handle does not override the admitted field verdict")
				}
				require.Equal(t, "Visible face", actor["about"].(map[string]any)["displayName"])
			})
		}
	}
}
