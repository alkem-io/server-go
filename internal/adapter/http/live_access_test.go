package http_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// A failed live-access check answers 503 and says so in the log, with the scope and the size of the question.
func TestLiveAccessRouteLogsAFailedCheck(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	_, handler := httpadapter.LiveAccessRoute(uuid.New(), func(context.Context, domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
		return nil, errors.New("database unavailable")
	})
	body := `{"scope":{"scope":"subtree","id":"` + uuid.NewString() + `"},"pairs":[{"document":"` + uuid.NewString() + `","actor":"` + uuid.NewString() + `"}]}`
	request := httptest.NewRequestWithContext(app.WithRequestLogger(t.Context(), zap.New(core)), http.MethodPost, "/internal/authz/live-access", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	entries := logs.FilterMessage("live access check failed").All()
	require.Len(t, entries, 1)
	require.Equal(t, "subtree", entries[0].ContextMap()["scope"])
	require.EqualValues(t, 1, entries[0].ContextMap()["pairs"])
}
