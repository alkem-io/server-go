package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/service"
)

type recheckAuth struct {
	allowed bool
	err     error
	asked   []string
}

func (a *recheckAuth) CheckPrivilege(_ context.Context, actor, privilege, file string) (*port.AuthResult, error) {
	a.asked = append(a.asked, actor+" "+privilege+" "+file)
	if a.err != nil {
		return nil, a.err
	}
	return &port.AuthResult{Allowed: a.allowed}, nil
}

func TestRenameRechecksTheTokenActor(t *testing.T) {
	token := &model.AccessToken{ActorID: "actor", FileID: "file"}
	for _, tc := range []struct {
		name, method, path, override string
		auth                         *recheckAuth
		token                        *model.AccessToken
		status                       int
		asked                        string
	}{
		{"token save", http.MethodPost, "/wopi/files/file/contents", "", &recheckAuth{}, token, http.StatusOK, ""},
		{"token save override", http.MethodPost, "/wopi/files/file", "PUT", &recheckAuth{}, token, http.StatusOK, ""},
		{"verdict unavailable", http.MethodPost, "/wopi/files/file", "RENAME_FILE", &recheckAuth{err: errors.New("down")}, token, http.StatusServiceUnavailable, "actor update file"},
		{"allowed rename", http.MethodPost, "/wopi/files/file", "RENAME_FILE", &recheckAuth{allowed: true}, token, http.StatusOK, "actor update file"},
		{"refused rename", http.MethodPost, "/wopi/files/file", "RENAME_FILE", &recheckAuth{}, token, http.StatusForbidden, "actor update file"},
		{"no token", http.MethodPost, "/wopi/files/file", "RENAME_FILE", &recheckAuth{allowed: true}, nil, http.StatusForbidden, ""},
		{"no checker", http.MethodPost, "/wopi/files/file", "RENAME_FILE", nil, token, http.StatusForbidden, ""},
		{"a read is not re-checked", http.MethodGet, "/wopi/files/file/contents", "", &recheckAuth{}, token, http.StatusOK, ""},
		{"a lock is not re-checked", http.MethodPost, "/wopi/files/file", "LOCK", &recheckAuth{}, token, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var auth port.AuthService
			if tc.auth != nil {
				auth = tc.auth
			}
			handler := RecheckMiddleware(auth, zap.NewNop())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			request := httptest.NewRequest(tc.method, tc.path, nil)
			request.Header.Set("X-WOPI-Override", tc.override)
			if tc.token != nil {
				request = request.WithContext(context.WithValue(request.Context(), tokenContextKey, tc.token))
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			require.Equal(t, tc.status, recorder.Code)
			if tc.auth != nil {
				expected := []string(nil)
				if tc.asked != "" {
					expected = []string{tc.asked}
				}
				require.Equal(t, expected, tc.auth.asked)
			}
		})
	}
}

func TestInternalTokenIssueUsesTheAdmittedActorAndEditorMode(t *testing.T) {
	actor := uuid.New()
	probe := &recheckAuth{}
	authority := TokenIssueAuth{AuthService: probe}

	for _, editable := range []bool{true, false} {
		sent := fmt.Sprintf(`{"actor":%q,"editable":%t,"documentId":"d"}`, actor.String(), editable)
		handler := StatedActorMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, actor.String(), ActorIDFromContext(r.Context()))
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, sent, string(raw))
			read, err := authority.CheckPrivilege(r.Context(), actor.String(), "read", "d")
			require.NoError(t, err)
			require.True(t, read.Allowed)
			write, err := authority.CheckPrivilege(r.Context(), actor.String(), "update-content", "d")
			require.NoError(t, err)
			require.Equal(t, editable, write.Allowed)
			w.WriteHeader(http.StatusOK)
		}))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/internal/wopi/token", strings.NewReader(sent)))
		require.Equal(t, http.StatusOK, recorder.Code)
	}
	require.Empty(t, probe.asked, "the internal token route uses the prior admission")

	handler := StatedActorMiddleware(http.NotFoundHandler())
	for _, refused := range []string{`{"documentId":"d","editable":true}`, `{"actor":"` + actor.String() + `"}`, `not json`} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/internal/wopi/token", strings.NewReader(refused)))
		require.Equal(t, http.StatusBadRequest, recorder.Code, refused)
	}
	read, err := authority.CheckPrivilege(t.Context(), actor.String(), "read", "d")
	require.NoError(t, err)
	require.False(t, read.Allowed)
	require.Equal(t, []string{actor.String() + " read d"}, probe.asked, "public token issue still checks READ")
}

// The stated editor mode admits the issue; the re-check of the stored token asks Core, which may have revoked since.
func TestInternalTokenIssueRechecksCoreAfterStoring(t *testing.T) {
	actor, probe, files := uuid.New(), &recheckAuth{}, newHandlerMockFileService()
	files.docs["d"] = &model.Document{ID: "d", AuthorizationPolicyID: "p",
		MimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}
	tokens := service.NewTokenService(&memTokenRepo{tokens: map[string]*model.AccessToken{}}, files,
		TokenIssueAuth{AuthService: probe}, testHandlerDiscoverySvc(), "secret", "https://wopi.example.com",
		"https://wopi.example.com", zap.NewNop())
	tokens.Core = probe // as wopi.New

	body := fmt.Sprintf(`{"actor":%q,"editable":true,"documentId":"d"}`, actor.String())
	recorder := httptest.NewRecorder()
	StatedActorMiddleware(NewTokenHandler(tokens, zap.NewNop())).ServeHTTP(recorder,
		httptest.NewRequest(http.MethodPost, "/internal/wopi/token", strings.NewReader(body)))

	require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	require.NotContains(t, recorder.Body.String(), "accessToken")
	require.Equal(t, []string{actor.String() + " update-content p"}, probe.asked)
}
