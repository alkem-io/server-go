package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/app"
)

type taskRows []app.TaskRow

func (rows taskRows) ReadMyTasks(context.Context, *time.Time, *uuid.UUID, int32) ([]app.TaskRow, error) {
	return rows, nil
}

// A task whose space is gone or no longer readable (bootPost answers not-found for it, as post(id) still does) is skipped:
// the page goes on with the other tasks instead of failing as a whole.
func TestMyTasksSkipsATaskWhoseSpaceIsNotReadable(t *testing.T) {
	gone, kept, handle := uuid.New(), uuid.New(), "task"
	headers := app.BootDocument{
		gone: {ID: gone, Type: "post", Handle: &handle, Privileges: []string{"READ"}, Post: &app.PostDocument{ID: gone, Space: uuid.New()}},
		kept: {ID: kept, Type: "post", Handle: &handle, Privileges: []string{"READ"}},
	}
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Directives: Directives(), Resolvers: &Resolver{
		Svc: &app.Services{MyTasks: &app.MyTasks{Repo: taskRows{{ID: gone}, {ID: kept}}, Reader: &app.SubtreeService{Repository: headerRepo{headers: headers}}}}}}))
	body, err := json.Marshal(map[string]any{"query": `{myTasks(first:5){edges{node{id}} pageInfo{hasNextPage endCursor}}}`})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	var result struct {
		Data struct {
			MyTasks struct {
				Edges []struct{ Node struct{ ID uuid.UUID } }
			}
		}
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors, response.Body.String())
	require.Len(t, result.Data.MyTasks.Edges, 1, response.Body.String())
	require.Equal(t, kept, result.Data.MyTasks.Edges[0].Node.ID)
}
