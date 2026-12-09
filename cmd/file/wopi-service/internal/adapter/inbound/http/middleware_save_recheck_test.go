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

// TestEveryChangeRechecksTheTokenActor: a save asks UPDATE_CONTENT and a rename UPDATE
// for the token's actor, refused when the verdict is no or unavailable; reads are not re-checked.
func TestEveryChangeRechecksTheTokenActor(t *testing.T) {
	token := &model.AccessToken{ActorID: "actor", FileID: "file"}
	for _, tc := range []struct {
		name, method, path, override string
		auth                         *recheckAuth
		token                        *model.AccessToken
		status                       int
		asked                        string
	}{
		{"allowed save", http.MethodPost, "/wopi/files/file/contents", "", &recheckAuth{allowed: true}, token, http.StatusOK, "actor update-content file"},
		{"withdrawn right", http.MethodPost, "/wopi/files/file/contents", "", &recheckAuth{}, token, http.StatusForbidden, "actor update-content file"},
		{"verdict unavailable", http.MethodPost, "/wopi/files/file/contents", "", &recheckAuth{err: errors.New("down")}, token, http.StatusServiceUnavailable, "actor update-content file"},
		{"allowed rename", http.MethodPost, "/wopi/files/file", "RENAME_FILE", &recheckAuth{allowed: true}, token, http.StatusOK, "actor update file"},
		{"refused rename", http.MethodPost, "/wopi/files/file", "RENAME_FILE", &recheckAuth{}, token, http.StatusForbidden, "actor update file"},
		{"no token", http.MethodPost, "/wopi/files/file/contents", "", &recheckAuth{allowed: true}, nil, http.StatusForbidden, ""},
		{"no checker", http.MethodPost, "/wopi/files/file/contents", "", nil, token, http.StatusForbidden, ""},
		{"a read is not re-checked", http.MethodGet, "/wopi/files/file/contents", "", &recheckAuth{}, token, http.StatusOK, ""},
		{"a lock is not re-checked", http.MethodPost, "/wopi/files/file", "LOCK", &recheckAuth{}, token, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var auth port.AuthService
			if tc.auth != nil {
				auth = tc.auth
			}
			var saver string
			handler := RecheckMiddleware(auth, zap.NewNop())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				saver, _ = port.SaverFrom(r.Context())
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
			if tc.status == http.StatusOK && tc.asked != "" {
				require.Equal(t, "actor", saver, "an admitted change carries the token's actor to the save")
			}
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
