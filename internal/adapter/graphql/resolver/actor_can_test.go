package resolver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestCanFieldsUseOnlyFinalSQLAnswers(t *testing.T) {
	for _, test := range []struct {
		name, nodeType, gqlType, field string
		answer                         *bool
	}{
		{"space read true", "space", "Space", "read", new(true)},
		{"locked space", "space", "Space", "read", new(false)},
		{"root dependent action", "space", "Space", "manageTemplates", new(true)},
		{"actor read false", "user", "User", "read", new(false)},
		{"actor update true", "user", "User", "update", new(true)},
		{"parked actor can beyond the face", "guest", "User", "read", new(false)},
		{"missing space answer", "space", "Space", "read", nil},
		{"missing actor answer", "user", "User", "read", nil},
		{"unselected absent answers", "user", "User", "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			header := typedRouteSpaceHeader()
			header.Type = test.nodeType
			if test.nodeType == "guest" {
				header.Details.IsActor = true
				header.Details.ParkedFrom = "user"
			}
			header.Privileges = []string{"READ", "READ_META"}
			header.Details.ReadFieldVerdicts = map[string]bool{"id": true, "can": true}
			if test.answer != nil {
				header.Details.ReadFieldVerdicts["can."+test.field] = *test.answer
			}
			repo := headerRepo{headers: app.BootDocument{header.ID: header}}
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{
				Directives: Directives(), Resolvers: &Resolver{Svc: &app.Services{Boot: &app.BootService{Reader: &app.SubtreeService{Repository: repo}}}},
			}))
			selection := ""
			if test.field != "" {
				selection = "... on " + test.gqlType + " { can { verdict: " + test.field + " } }"
			}
			raw, err := json.Marshal(map[string]any{
				"query":     "query($id:UUID!){node(id:$id){id " + selection + "}}",
				"variables": map[string]any{"id": header.ID},
			})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(raw))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var result struct {
				Data struct {
					Node *struct {
						ID  uuid.UUID
						Can struct{ Verdict bool }
					}
				}
				Errors gqlerror.List
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			if header.Details.IsActor {
				require.Len(t, result.Errors, 1, response.Body.String())
				require.Contains(t, result.Errors[0].Message, "reader-2", "an actor face's can is beyond the face: removed read path reader-2")
				require.Nil(t, result.Data.Node)
				return
			}
			if test.answer == nil && test.field != "" {
				require.Len(t, result.Errors, 1, response.Body.String())
				require.Equal(t, domain.ErrUnavailable.Error(), result.Errors[0].Message)
				require.Nil(t, result.Data.Node, "an absent SQL answer must not become false or an empty privilege list")
				return
			}
			require.Empty(t, result.Errors, response.Body.String())
			require.NotNil(t, result.Data.Node)
			require.Equal(t, header.ID, result.Data.Node.ID)
			if test.answer != nil {
				require.Equal(t, *test.answer, result.Data.Node.Can.Verdict, response.Body.String())
			}
		})
	}
}

func TestUserProjectionDoesNotRequireAnUnselectedHandle(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(map[bool]string{false: "unselected absent", true: "selected stored"}[selected], func(t *testing.T) {
			header := typedRouteSpaceHeader()
			header.Type = "user"
			header.Details.IsActor = true
			header.Details.ReadFieldVerdicts = map[string]bool{"id": true, "actorType": true, "about": true, "displayName": true, "handle": selected}
			fields := "id actorType about{displayName}"
			if selected {
				fields += " handle"
			} else {
				header.Handle = nil
			}
			repo := headerRepo{headers: app.BootDocument{header.ID: header}}
			reader := &app.SubtreeService{Repository: repo}
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Directives: Directives(), Resolvers: &Resolver{Svc: &app.Services{Boot: &app.BootService{Reader: reader}}}}))
			body, err := json.Marshal(map[string]any{"query": "query($id:UUID!){node(id:$id){...on User{" + fields + "}}}", "variables": map[string]any{"id": header.ID}})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var result struct {
				Data   struct{ Node map[string]any }
				Errors []any
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
			require.Empty(t, result.Errors)
			require.Equal(t, header.ID.String(), result.Data.Node["id"])
			if selected {
				require.Equal(t, *header.Handle, result.Data.Node["handle"])
			} else {
				require.NotContains(t, result.Data.Node, "handle")
			}
		})
	}
}
