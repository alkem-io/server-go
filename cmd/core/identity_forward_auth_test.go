package main

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/session"
)

const (
	gatewayActorAuth = "/internal/forward-auth"
	gatewayAppAuth   = "/internal/forward-auth/app"
	gatewayGraphQL   = "/internal/app/graphql"
	contextHeader    = "X-Alkemio-Request-Context"
	actorIDHeader    = "X-Alkemio-Actor-Id"
)

type gatewaySessionStore struct {
	session.Store
	record *session.Session
	err    error
	reads  int
}

type gatewayBearer struct{ claims middleware.BearerIdentity }

func (b gatewayBearer) Verify(context.Context, string) (middleware.BearerIdentity, error) {
	return b.claims, nil
}

func (s *gatewaySessionStore) Get(context.Context, string) (*session.Session, error) {
	s.reads++
	return s.record, s.err
}

func gatewayTestRouter(t *testing.T, auth middleware.AuthConfig, graphql http.Handler) (public, internal http.Handler) {
	t.Helper()
	deps := spacesRouterFixture(t)
	deps.private = middleware.Auth(auth, deps.logger, graphql)
	public, err := buildRouter(t.Context(), deps)
	require.NoError(t, err)
	private := chi.NewRouter()
	mountApplicationGateway(private, deps.cfg, auth, graphql, deps.logger)
	return public, private
}

func gatewayTestCookie(sc *middleware.SessionConfig) *http.Cookie {
	return &http.Cookie{
		Name: sc.CookieName, Value: middleware.SignSession("s", sc.Key),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
}

func TestGatewayAppReusesSessionAdmission(t *testing.T) {
	t.Parallel()
	actorID, subject := uuid.New(), uuid.New()
	issuedAt := time.Now().UTC().Truncate(time.Second)
	idleExpiry, absoluteExpiry := issuedAt.Add(time.Hour), issuedAt.Add(2*time.Hour)
	store := &gatewaySessionStore{record: &session.Session{
		ActorID: actorID, Sub: subject, CreatedAt: issuedAt.Unix(),
		AbsoluteExpiresAt: absoluteExpiry.Unix(), ValidUntil: idleExpiry,
		VerifiedEmail: "id@example.test", AMR: []string{"pwd"}, AAL2: true, SecondFactorWays: new(1),
	}}
	sessionConfig := &middleware.SessionConfig{
		Store: store, CookieName: "session", Key: make([]byte, 32), IdleTTL: time.Hour,
		PrivilegedSessionMaxAge: time.Minute,
	}
	var admissions, operations int
	_, internal := gatewayTestRouter(t, middleware.AuthConfig{
		Session: sessionConfig,
		Resolve: func(ctx context.Context, actor, kratos uuid.UUID) (app.ActorContext, error) {
			admissions++
			require.Equal(t, actorID, actor)
			require.Equal(t, subject, kratos)
			return app.ActorFrom(ctx), nil
		},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operations++
		actor := app.ActorFrom(r.Context())
		require.Equal(t, app.ActorContext{
			Requester: actorID, Effective: actorID, KratosID: subject, VerifiedEmail: "id@example.test",
			Authentication: app.SessionInfo{Authenticated: true, IssuedAt: &issuedAt, AuthenticatedAt: &issuedAt, Fresh: true, AuthMethods: []string{"pwd"}, AAL2: true, SecondFactorWays: new(1)},
		}, actor)
		resolved, ok := app.SessionResolutionFrom(r.Context())
		require.True(t, ok)
		require.Equal(t, app.SessionResolution{
			State: app.SessionValid, Actor: actor, ExpiresAt: idleExpiry, AbsoluteExpiresAt: absoluteExpiry,
		}, resolved)
		matrix := app.MatrixAccessService{UserID: func(id uuid.UUID) string { return id.String() }}
		metadata, err := matrix.Metadata(r.Context())
		require.NoError(t, err)
		require.Equal(t, actorID.String(), metadata.UserID)
		require.Equal(t, idleExpiry, metadata.ExpiresAt)
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodGet, gatewayAppAuth, nil)
	request.AddCookie(gatewayTestCookie(sessionConfig))
	auth := httptest.NewRecorder()
	internal.ServeHTTP(auth, request)
	require.Equal(t, http.StatusNoContent, auth.Code, auth.Body.String())
	assertion := auth.Header().Get(contextHeader)
	require.NotEmpty(t, assertion)
	require.Zero(t, operations)

	operation := httptest.NewRequest(http.MethodPost, gatewayGraphQL, nil)
	operation.Header.Set(contextHeader, assertion)
	operation.Header.Set("Authorization", "Basic rejected-on-the-direct-route")
	result := httptest.NewRecorder()
	internal.ServeHTTP(result, operation)
	require.Equal(t, http.StatusNoContent, result.Code, result.Body.String())
	require.Equal(t, 1, operations)
	require.Equal(t, 1, store.reads)
	require.Equal(t, 1, admissions)
}

func TestGatewayAppKeepsAnonymousAndIsolatesPrivateRoutes(t *testing.T) {
	t.Parallel()
	var operations int
	public, internal := gatewayTestRouter(t, middleware.AuthConfig{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operations++
		require.True(t, app.ActorFrom(r.Context()).Anonymous)
		require.Equal(t, entity.AnonymousActorID, app.VerdictActor(r.Context()))
		_, hasSession := app.SessionResolutionFrom(r.Context())
		require.False(t, hasSession)
		w.WriteHeader(http.StatusNoContent)
	}))
	anonymous := httptest.NewRecorder()
	internal.ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, gatewayAppAuth, nil))
	require.Equal(t, http.StatusNoContent, anonymous.Code)
	assertion := anonymous.Header().Get(contextHeader)
	require.NotEmpty(t, assertion)

	for _, tc := range []struct {
		name   string
		values []string
		want   int
	}{
		{"anonymous application", []string{assertion}, http.StatusNoContent},
		{"missing context", nil, http.StatusUnauthorized},
		{"malformed encoding", []string{"!"}, http.StatusUnauthorized},
		{"malformed JSON", []string{base64.RawURLEncoding.EncodeToString([]byte("{"))}, http.StatusUnauthorized},
		{"missing authentication", []string{base64.RawURLEncoding.EncodeToString([]byte(
			`{"requester":"10000000-0000-4000-8000-000000000001","effective":"10000000-0000-4000-8000-000000000001"}`))}, http.StatusUnauthorized},
		{"invalid cookie expiry", []string{base64.RawURLEncoding.EncodeToString([]byte(
			`{"requester":"10000000-0000-4000-8000-000000000001","effective":"10000000-0000-4000-8000-000000000001","session":{"authenticated":true},"cookieSession":{}}`))}, http.StatusUnauthorized},
		{"ambiguous context", []string{assertion, assertion}, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, gatewayGraphQL, nil)
			for _, value := range tc.values {
				request.Header.Add(contextHeader, value)
			}
			response := httptest.NewRecorder()
			internal.ServeHTTP(response, request)
			require.Equal(t, tc.want, response.Code)
		})
	}
	require.Equal(t, 1, operations)

	for _, path := range []string{gatewayActorAuth, gatewayAppAuth, gatewayGraphQL, "/internal/files/test"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set(contextHeader, assertion)
		response := httptest.NewRecorder()
		public.ServeHTTP(response, request)
		require.Equal(t, http.StatusNotFound, response.Code)
		require.Empty(t, response.Header().Get(contextHeader))
	}
	request := httptest.NewRequest(http.MethodPost, "/api/private/graphql", nil)
	request.Header.Set(contextHeader, "untrusted")
	response := httptest.NewRecorder()
	public.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, 2, operations)
}

func TestGatewayActorAuthUsesTheCollaborationHeader(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	guestID := uuid.New()
	sc := &middleware.SessionConfig{
		Store: &gatewaySessionStore{record: &session.Session{
			ActorID: guestID, CreatedAt: now.Unix(),
			AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ValidUntil: now.Add(30 * time.Minute),
		}},
		CookieName: "session", Key: make([]byte, 32), GuestIdleTTL: time.Hour,
	}
	_, internal := gatewayTestRouter(t, middleware.AuthConfig{
		Session: sc,
		Resolve: func(ctx context.Context, actor, provider uuid.UUID) (app.ActorContext, error) {
			require.Equal(t, guestID, actor)
			require.Equal(t, uuid.Nil, provider)
			return app.ActorFrom(ctx), nil
		},
	}, http.NotFoundHandler())
	for _, tc := range []struct {
		cookie *http.Cookie
		actor  uuid.UUID
	}{
		{nil, uuid.Nil},
		{gatewayTestCookie(sc), guestID},
	} {
		request := httptest.NewRequest(http.MethodGet, gatewayActorAuth, nil)
		if tc.cookie != nil {
			request.AddCookie(tc.cookie)
		}
		response := httptest.NewRecorder()
		internal.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, tc.actor.String(), response.Header().Get(actorIDHeader))
		require.Empty(t, response.Header().Get(contextHeader))
	}
}

func TestGatewayCanShareTheFileAccessRouter(t *testing.T) {
	t.Parallel()
	deps := spacesRouterFixture(t)
	r := chi.NewRouter()
	auth := middleware.AuthConfig{}
	httpadapter.AuthzCheckRoutes(r, &app.FileAccessService{}, func(next http.Handler) http.Handler { return next })
	mountApplicationGateway(r, deps.cfg, auth, http.NotFoundHandler(), deps.logger)
	gateway := httptest.NewRecorder()
	r.ServeHTTP(gateway, httptest.NewRequest(http.MethodGet, gatewayAppAuth, nil))
	require.Equal(t, http.StatusNoContent, gateway.Code)

	request := httptest.NewRequest(http.MethodPost, "/internal/authz/file", strings.NewReader(`{"file":"`+uuid.NewString()+`","actor":"`+uuid.NewString()+`"}`))
	request.Header.Set(contextHeader, gateway.Header().Get(contextHeader))
	request.Header.Set("Authorization", "Bearer refused")
	file := httptest.NewRecorder()
	r.ServeHTTP(file, request)
	require.Equal(t, http.StatusBadRequest, file.Code)
}

func TestGatewayAppRetainsSessionDenial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		store   error
		want    int
		retry   string
		cleared bool
	}{
		{"revoked session", &session.TerminatedError{Reason: "logout"}, http.StatusUnauthorized, "", true},
		{"session store outage", errors.New("store unavailable"), http.StatusServiceUnavailable, "5", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := &middleware.SessionConfig{Store: &gatewaySessionStore{err: tc.store}, CookieName: "session", Key: make([]byte, 32)}
			_, internal := gatewayTestRouter(t, middleware.AuthConfig{Session: sc}, http.NotFoundHandler())
			for _, path := range []string{gatewayAppAuth, gatewayActorAuth} {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.AddCookie(gatewayTestCookie(sc))
				request.Header.Set("Origin", "https://platform.test")
				response := httptest.NewRecorder()
				internal.ServeHTTP(response, request)
				require.Equal(t, tc.want, response.Code, path)
				require.Equal(t, "https://platform.test", response.Header().Get("Access-Control-Allow-Origin"))
				require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
				require.Empty(t, response.Header().Get(contextHeader))
				require.Empty(t, response.Header().Get(actorIDHeader))
				require.Equal(t, tc.retry, response.Header().Get("Retry-After"))
				require.Equal(t, tc.cleared, response.Header().Get("Set-Cookie") != "")
			}
		})
	}
}

func TestGatewayAppRefusesUnrepresentableAuthenticationTime(t *testing.T) {
	t.Parallel()
	// The verifier can admit a numeric issued-at claim that RFC3339 cannot represent.
	issuedAt := time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)
	_, internal := gatewayTestRouter(t, middleware.AuthConfig{
		Bearer: gatewayBearer{claims: middleware.BearerIdentity{ActorID: uuid.New(), IssuedAt: &issuedAt}},
		Resolve: func(ctx context.Context, _, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorFrom(ctx), nil
		},
	}, http.NotFoundHandler())
	request := httptest.NewRequest(http.MethodGet, gatewayAppAuth, nil)
	request.Header.Set("Authorization", "Bearer fixture")
	response := httptest.NewRecorder()
	internal.ServeHTTP(response, request)
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Empty(t, response.Header().Get(contextHeader))
}
