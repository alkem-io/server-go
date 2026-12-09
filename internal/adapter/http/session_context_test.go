package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
)

func sessionFixtureActor(ctx context.Context, _, _ uuid.UUID) (app.ActorContext, error) {
	return app.ActorFrom(ctx), nil
}

func TestAuthCarriesTheCanonicalSessionResolutionToMetadata(t *testing.T) {
	store := resolutionStore(t)
	observed := &sessionReadOutage{Store: store}
	sc := &middleware.SessionConfig{Store: observed, CookieName: "metadata-session", Key: mustDecode(key32()), IdleTTL: time.Hour}
	record := resolutionSession()
	record.LastExtendedAt = time.Now().Add(-time.Hour).Unix()
	sid, err := store.Create(t.Context(), record)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodGet, "/graphql", nil)
	request.AddCookie(sc.SessionCookie(middleware.SignSession(sid, sc.Key), 3600))
	var carried app.SessionResolution
	handler := middleware.Auth(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}, zap.NewNop(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var ok bool
		carried, ok = app.SessionResolutionFrom(r.Context())
		require.True(t, ok, "metadata must receive the resolved session without another store lookup")
		require.Equal(t, app.SessionValid, carried.State)
		require.Equal(t, app.ActorFrom(r.Context()), carried.Actor)
		require.EqualValues(t, 2, observed.reads.Load(), "only the initial read and post-renewal recheck are needed")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, sid, carried.SessionID)
	require.NotNil(t, carried.Renewal)
	fresh, err := store.Get(t.Context(), sid)
	require.NoError(t, err)
	require.Equal(t, fresh.ValidUntil, carried.ExpiresAt)
	require.Equal(t, carried.ExpiresAt, carried.Renewal.ExpiresAt)
	require.NotEqual(t, time.Unix(record.ExpiresAt, 0), carried.ExpiresAt, "metadata must not use the expired provider token's expiry")

	for _, invalid := range []bool{false, true} {
		request := httptest.NewRequest(http.MethodGet, "/graphql", nil)
		if invalid {
			request.AddCookie(sc.SessionCookie("tampered", 3600))
		}
		called := false
		handler := middleware.Auth(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}, zap.NewNop(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			called = true
			_, ok := app.SessionResolutionFrom(r.Context())
			require.False(t, ok, "an anonymous request has no verified cookie-session metadata")
			require.True(t, app.ActorFrom(r.Context()).Anonymous)
		}))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, !invalid, called)
		if invalid {
			require.Equal(t, http.StatusUnauthorized, response.Code)
		}
	}
}
