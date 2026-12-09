package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/metadatastore/inmemory"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/persistence/inprocess"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
	outbound "github.com/alkem-io/server-go/internal/adapter/collab"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func TestWhiteboardEditPrivateH2C(t *testing.T) {
	id := uuid.New()
	checkpoints := inprocess.New()
	manager := service.NewManager(t.Context(), service.Deps{Metadata: inmemory.New(), Checkpoint: checkpoints},
		service.RoomConfig{}, nil, zap.NewNop())
	t.Cleanup(manager.Close)
	require.NoError(t, manager.PreRegister(t.Context(), model.Metadata{ID: model.DocumentID(id.String()), ContentType: model.ContentTypeWhiteboard}))

	router := NewMemoMarkdownRouter(nil)
	MountWhiteboardEdit(router, manager)
	core, logs := observer.New(zap.InfoLevel)
	private := httptest.NewUnstartedServer(logging.HTTP(zap.New(core), true)(router))
	private.Config.Protocols = new(http.Protocols)
	private.Config.Protocols.SetUnencryptedHTTP2(true)
	private.Start()
	t.Cleanup(private.Close)

	path := "/internal/whiteboards/" + id.String() + "/edit"
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"operations":[]}`)))
	require.Equal(t, http.StatusBadRequest, resp.Code)
	resp = httptest.NewRecorder()
	newTestRouter(t).ServeHTTP(resp, httptest.NewRequest(http.MethodPost, path, nil))
	require.Equal(t, http.StatusNotFound, resp.Code)

	client := outbound.NewWhiteboardEditor(private.URL)
	correlation := uuid.New()
	ctx := logging.WithCorrelation(t.Context(), &correlation)
	shape := "ellipse"
	edit := app.WhiteboardEdit{Actor: uuid.New(), Operations: []app.WhiteboardOperation{{Op: "addShape", Shape: &shape}}}
	result, err := client.EditWhiteboard(ctx, id, edit)
	require.NoError(t, err)
	require.Equal(t, app.WhiteboardEditSuccess, result.Outcome)
	require.Len(t, result.AddedElementIDs, 1)
	checkpoint, err := checkpoints.LoadCheckpoint(t.Context(), backend.DocumentID(id.String()))
	require.NoError(t, err)
	require.NotEmpty(t, checkpoint.Update)

	edit.Operations[0].Op = "unsupported"
	result, err = client.EditWhiteboard(ctx, id, edit)
	require.NoError(t, err)
	require.NotEqual(t, app.WhiteboardEditSuccess, result.Outcome)
	require.Eventually(t, func() bool { return logs.FilterMessage("request completed").Len() == 2 }, time.Second, time.Millisecond)
	requests := logs.FilterMessage("request completed").All()
	require.Len(t, requests, 2)
	require.Equal(t, "success", requests[0].ContextMap()["outcome"])
	require.Equal(t, "error", requests[1].ContextMap()["outcome"])
	for _, entry := range requests {
		require.Equal(t, correlation.String(), entry.ContextMap()["correlationId"])
	}
	failure := logs.FilterMessage("request failed").All()
	require.Len(t, failure, 1)
	require.Equal(t, correlation.String(), failure[0].ContextMap()["correlationId"])
	require.EqualValues(t, http.StatusOK, failure[0].ContextMap()["status"])

	scene, err := client.ReadWhiteboardScene(ctx, id)
	require.NoError(t, err)
	require.Len(t, scene.Elements, 1)
	var element struct{ Type string }
	require.NoError(t, json.Unmarshal(scene.Elements[0], &element))
	require.Equal(t, "ellipse", element.Type)
	require.Empty(t, scene.Files)
	_, err = client.ReadWhiteboardScene(ctx, uuid.New())
	require.Error(t, err)
	bad := httptest.NewRecorder()
	router.ServeHTTP(bad, httptest.NewRequest(http.MethodGet, "/internal/whiteboards/not-a-uuid/scene", nil))
	require.Equal(t, http.StatusBadRequest, bad.Code)
	manager.Close()
	unavailable := httptest.NewRecorder()
	router.ServeHTTP(unavailable, httptest.NewRequest(http.MethodGet, strings.TrimSuffix(path, "/edit")+"/scene", nil))
	require.Equal(t, http.StatusServiceUnavailable, unavailable.Code)
	require.NotContains(t, unavailable.Body.String(), `"elements"`)
}
