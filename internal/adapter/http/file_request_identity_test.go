package http_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type downloadRequestContext struct {
	fileverdict.Transport
	actors []uuid.UUID
}

func (c *downloadRequestContext) CheckFile(_ context.Context, request fileverdict.FileRequest) error {
	c.actors = append(c.actors, request.Actor)
	return domain.ErrForbidden
}

func TestPublicFileRequestUsesOnlyRequestIdentity(t *testing.T) {
	seen := &downloadRequestContext{}
	verdicts, err := fileverdict.NewCoreVerdictClient(seen)
	require.NoError(t, err)
	router := chi.NewRouter()
	httpadapter.FileDownloadRoutes(router, &app.FileDownloadService{Verdicts: verdicts}, zap.NewNop())
	request := func(values ...string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/files/"+uuid.NewString(), nil)
		for _, value := range values {
			req.Header.Add(middleware.ForwardedActorIDHeader, value)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response.Code
	}
	actor := uuid.New()
	require.Equal(t, http.StatusUnauthorized, request())
	require.Equal(t, http.StatusUnauthorized, request("invalid"))
	require.Equal(t, http.StatusUnauthorized, request(actor.String(), uuid.Nil.String()))
	require.Empty(t, seen.actors)
	require.Equal(t, http.StatusForbidden, request(actor.String()))
	require.Equal(t, http.StatusForbidden, request(uuid.Nil.String()))
	require.Equal(t, []uuid.UUID{actor, entity.AnonymousActorID}, seen.actors)
}
