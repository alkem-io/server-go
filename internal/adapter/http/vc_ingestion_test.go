package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

type ingestionLimitRepository struct {
	app.SubtreeRepository
	job         app.VCIngestionJob
	header      *app.NodeHeader
	completions []app.VCIngestionCompletion
}

func (r *ingestionLimitRepository) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r *ingestionLimitRepository) ReadSubtreePage(_ context.Context, q app.SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*app.SubtreeListing, error) {
	rows := q.IDs
	if q.Root != uuid.Nil {
		rows = []uuid.UUID{q.Root}
	}
	headers := app.BootDocument{}
	for _, id := range rows {
		headers[id] = r.header
	}
	return &app.SubtreeListing{Rows: rows, Headers: headers, RootVisible: true, FiltersValid: true, CursorValid: true, Ended: true}, nil
}

func (r *ingestionLimitRepository) ReadVCIngestion(context.Context, app.VCIngestionRef) (app.VCIngestionState, error) {
	return app.VCIngestionState{Job: r.job}, nil
}

func (r *ingestionLimitRepository) StartVCIngestion(context.Context, app.VCIngestionRef, app.VCIngestionJob) error {
	return nil
}

func (r *ingestionLimitRepository) AcceptVCIngestionCompletion(_ context.Context, c app.VCIngestionCompletion) error {
	r.completions = append(r.completions, c)
	return nil
}

func (r *ingestionLimitRepository) ReadCapturePosts(context.Context, []uuid.UUID, int, *int) ([]app.PostPage, error) {
	return []app.PostPage{{Readable: true, Rows: make([]*app.PostDocument, 101)}}, nil
}

func (r *ingestionLimitRepository) ReadCaptureSpaceKeys(context.Context, []uuid.UUID, int) ([]uuid.UUID, error) {
	return nil, nil
}

func TestVCIngestionReadLogsCaptureLimitOnceAndReturnsNotFound(t *testing.T) {
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	contributor, source := uuid.New(), uuid.New()
	content := "private-source-marker"
	repo := &ingestionLimitRepository{
		job: app.VCIngestionJob{PersonaID: uuid.New(), Type: "space", SourceID: &source},
		header: &app.NodeHeader{ID: source, Type: "space", DisplayName: new("private-title-marker"),
			Privileges: []string{"READ"}, Details: app.NodeDetails{
				ReadFieldPrivileges: map[string]string{"description": "READ"},
				Meta:                &app.Meta{Description: &content},
			}},
	}
	service := app.VCIngestions{Reader: &app.SubtreeService{Repository: repo}, Repository: repo, Actor: uuid.New()}
	ref := app.VCIngestionRef{InvocationID: uuid.New(), AgentID: contributor}
	router := chi.NewRouter()
	router.Get("/internal/ai/ingestions/{invocation}", VCIngestionInput(service))
	request := httptest.NewRequestWithContext(app.WithRequestLogger(t.Context(), logger), http.MethodGet,
		"/internal/ai/ingestions/"+ref.InvocationID.String()+"?agent_id="+ref.AgentID.String(), nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusNotFound, response.Code)
	require.NotContains(t, response.Body.String(), "private-source-marker")
	require.Len(t, repo.completions, 1)
	require.Equal(t, app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1, Failed: true}, repo.completions[0])

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, lines, 1, output.String())
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &record))
	require.Equal(t, "vc_capture_limit", record["reason"])
	require.Equal(t, "per_parent_posts", record["limit"])
	require.Equal(t, contributor.String(), record["actorId"])
	require.Equal(t, source.String(), record["entityId"])
	require.NotContains(t, lines[0], "private-source-marker")
	require.NotContains(t, lines[0], "private-title-marker")
}
