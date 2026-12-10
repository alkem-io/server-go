package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

type admissionSessionStore struct {
	session.Store
	record *session.Session
	err    error
}

func (s admissionSessionStore) Get(context.Context, string) (*session.Session, error) {
	return s.record, s.err
}

type admissionBearer struct{ identity BearerIdentity }

func (b admissionBearer) Verify(context.Context, string) (BearerIdentity, error) {
	return b.identity, nil
}

func TestAuthAdmissionDoesNotTurnPresentedCredentialsIntoAnonymous(t *testing.T) {
	actor, subject := uuid.New(), uuid.New()
	now := time.Now()
	sc := &SessionConfig{CookieName: "admission-session", Key: []byte(uuid.NewString()), IdleTTL: time.Hour,
		Store: admissionSessionStore{record: &session.Session{ActorID: actor, Sub: subject,
			CreatedAt: now.Unix(), AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ValidUntil: now.Add(time.Hour),
			AMR: []string{"pwd"}}}}
	dependency := errors.New("actor database connection unavailable")
	for _, tc := range []struct {
		name       string
		cookie     string
		auth       []string
		resolveErr error
		storeErr   error
		anonymous  bool
		hasSession bool
		want       int
		calls      int
	}{
		{name: "absent", want: http.StatusOK, anonymous: true},
		{name: "idle-expired signed session", cookie: SignSession("idle-expired", sc.Key), storeErr: domain.ErrNotFound, want: http.StatusOK, anonymous: true},
		{name: "idle-expired signed session follows bearer admission", cookie: SignSession("idle-expired", sc.Key), storeErr: domain.ErrNotFound, auth: []string{"Bearer valid"}, want: http.StatusOK, calls: 1},
		{name: "terminated session cannot follow bearer admission", cookie: SignSession("terminated", sc.Key), storeErr: &session.TerminatedError{Reason: "logout"}, auth: []string{"Bearer valid"}, want: http.StatusUnauthorized},
		{name: "valid session", cookie: SignSession("valid", sc.Key), hasSession: true, want: http.StatusOK, calls: 1},
		{name: "invalid cookie", cookie: "tampered", want: http.StatusUnauthorized},
		{name: "invalid cookie cannot fall through to bearer", cookie: "tampered", auth: []string{"Bearer valid"}, want: http.StatusUnauthorized},
		{name: "malformed cookie", cookie: "\"unterminated", want: http.StatusUnauthorized},
		{name: "ambiguous cookie", cookie: SignSession("valid", sc.Key) + "; " + sc.CookieName + "=\"unterminated", want: http.StatusUnauthorized},
		{name: "session actor refused", cookie: SignSession("valid", sc.Key), resolveErr: app.ErrUnauthenticated, want: http.StatusUnauthorized, calls: 1},
		{name: "session actor dependency", cookie: SignSession("valid", sc.Key), resolveErr: dependency, want: http.StatusServiceUnavailable, calls: 1},
		{name: "valid bearer", auth: []string{"bEaReR valid"}, want: http.StatusOK, calls: 1},
		{name: "bearer actor refused", auth: []string{"Bearer valid"}, resolveErr: app.ErrUnauthenticated, want: http.StatusUnauthorized, calls: 1},
		{name: "bearer actor dependency", auth: []string{"Bearer valid"}, resolveErr: dependency, want: http.StatusServiceUnavailable, calls: 1},
		{name: "empty header", auth: []string{""}, want: http.StatusUnauthorized},
		{name: "unsupported scheme", auth: []string{"Basic abc"}, want: http.StatusUnauthorized},
		{name: "ambiguous authorization", auth: []string{"Bearer valid", "Bearer other"}, want: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var observed app.ActorContext
			var metadata bool
			sessionConfig := *sc
			if tc.storeErr != nil {
				sessionConfig.Store = admissionSessionStore{err: tc.storeErr}
			}
			cfg := AuthConfig{Session: &sessionConfig, Bearer: admissionBearer{BearerIdentity{ActorID: actor, KratosID: subject}},
				Resolve: func(ctx context.Context, id, external uuid.UUID) (app.ActorContext, error) {
					calls++
					require.Equal(t, actor, id)
					require.Equal(t, subject, external)
					return app.ActorFrom(ctx), tc.resolveErr
				}}
			core, logs := observer.New(zap.WarnLevel)
			handler := logging.HTTP(zap.New(core), false)(Auth(cfg, zap.New(core), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				observed = app.ActorFrom(r.Context())
				_, metadata = app.SessionResolutionFrom(r.Context())
			})))
			request := httptest.NewRequest(http.MethodPost, "/api/private/graphql", nil)
			if tc.cookie != "" {
				request.Header.Set("Cookie", sc.CookieName+"="+tc.cookie)
			}
			for _, value := range tc.auth {
				request.Header.Add("Authorization", value)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, tc.want, response.Code, response.Body.String())
			require.Equal(t, tc.calls, calls)
			if tc.want != http.StatusOK {
				require.Equal(t, app.ActorContext{}, observed, "refused admission must never run the operation")
				require.False(t, metadata)
				if tc.want == http.StatusServiceUnavailable {
					require.Equal(t, "5", response.Header().Get("Retry-After"))
					require.Empty(t, response.Header().Values("Set-Cookie"), "outage must preserve the session")
					warnings := logs.FilterLevelExact(zap.WarnLevel).All()
					require.Len(t, warnings, 1)
					requestID := response.Header().Get(logging.RequestHeader)
					require.NoError(t, uuid.Validate(requestID))
					require.Equal(t, requestID, warnings[0].ContextMap()["requestId"])
				} else {
					require.Contains(t, response.Body.String(), `"code":"UNAUTHENTICATED"`)
				}
				return
			}
			if tc.anonymous {
				require.True(t, observed.Anonymous)
				require.Equal(t, entity.AnonymousActorID, observed.Requester)
				require.Equal(t, entity.AnonymousActorID, observed.Effective)
				require.False(t, metadata)
			} else {
				require.Equal(t, actor, observed.Requester)
				require.Equal(t, actor, observed.Effective)
				require.True(t, observed.Authentication.Authenticated)
				require.Equal(t, tc.hasSession, metadata)
			}
		})
	}
}

func TestAuthRequiresActorAdmissionForVerifiedCredentials(t *testing.T) {
	handler := Auth(AuthConfig{Bearer: admissionBearer{BearerIdentity{ActorID: uuid.New()}}}, zap.NewNop(),
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unadmitted operation") }))
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Authorization", "Bearer verified")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "5", response.Header().Get("Retry-After"))
}

// A store failure is logged with the store's authored text; a request whose client left is not a store failure.
func TestAuthSessionFailureNamesTheStoreAndIgnoresCancellation(t *testing.T) {
	sc := &SessionConfig{CookieName: "admission-session", Key: []byte(uuid.NewString()), IdleTTL: time.Hour,
		Store: admissionSessionStore{err: logging.Diagnostic("redis session read").Wrap(errors.New("dial tcp 10.0.0.1:6379: refused"))}}
	for _, cancelled := range []bool{false, true} {
		core, logs := observer.New(zap.WarnLevel)
		handler := Auth(AuthConfig{Session: sc}, zap.New(core), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("unadmitted operation")
		}))
		ctx, cancel := context.WithCancel(t.Context())
		if cancelled {
			cancel()
		}
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/internal/forward-auth/app", nil)
		request.Header.Set("Cookie", sc.CookieName+"="+SignSession("valid", sc.Key))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		cancel()
		if cancelled {
			require.Equal(t, StatusClientClosedRequest, response.Code)
			require.Empty(t, logs.All())
			continue
		}
		require.Equal(t, http.StatusServiceUnavailable, response.Code)
		warnings := logs.FilterMessage("session store unavailable").All()
		require.Len(t, warnings, 1)
		require.Equal(t, "redis session read", warnings[0].ContextMap()["error"])
	}
}
