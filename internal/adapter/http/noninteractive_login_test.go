package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
)

func TestNonInteractiveLoginWire(t *testing.T) {
	id, actor, flow := uuid.New(), uuid.New(), uuid.New()
	signing := strings.Repeat("ab", 32)
	for _, tt := range []struct {
		name, message    string
		upstream, status int
		unlinked         bool
	}{
		{name: "login", upstream: http.StatusOK, status: http.StatusCreated},
		{name: "wrong credentials", upstream: http.StatusBadRequest, status: http.StatusUnauthorized, message: "invalid_credentials"},
		{name: "limited", upstream: http.StatusTooManyRequests, status: http.StatusTooManyRequests, message: "rate_limited"},
		{name: "upstream offline", upstream: http.StatusServiceUnavailable, status: http.StatusServiceUnavailable, message: "kratos_unavailable"},
		{name: "unlinked", upstream: http.StatusOK, status: http.StatusUnprocessableEntity, message: "actor_id_missing", unlinked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			email, password := "me@example.test", t.Name()
			mux := http.NewServeMux()
			mux.HandleFunc("GET /self-service/login/api", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusOK, map[string]any{"id": flow})
			})
			mux.HandleFunc("POST /self-service/login", func(w http.ResponseWriter, r *http.Request) {
				var input map[string]string
				err := json.NewDecoder(r.Body).Decode(&input)
				if err != nil || r.URL.Query().Get("flow") != flow.String() || input["method"] != "password" || input["identifier"] != email || input["password"] != password {
					t.Error("Kratos did not receive the native password login request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writeJSON(w, tt.upstream, map[string]any{"session": map[string]any{"identity": map[string]any{"id": id}}})
			})
			provider := httptest.NewServer(mux)
			defer provider.Close()
			resolve := func(_ context.Context, external uuid.UUID) (uuid.UUID, error) {
				require.Equal(t, id, external)
				if tt.unlinked {
					return uuid.Nil, errors.New("identity has no actor")
				}
				return actor, nil
			}
			cfg := config.NonInteractive{Enabled: true, SigningKey: signing, TokenTTLS: 14400}
			handler := NonInteractiveLogin(cfg, kratos.NewClient("", provider.URL).NativePasswordLogin, resolve, zap.NewNop())
			body, err := json.Marshal(map[string]string{"email": email, "password": password})
			require.NoError(t, err)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/auth/non-interactive-login", bytes.NewReader(body)))
			require.Equal(t, tt.status, resp.Code)
			require.Equal(t, "no-store", resp.Header().Get("Cache-Control"))
			if tt.message != "" {
				var denied struct {
					StatusCode int
					Message    string
				}
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &denied))
				require.Equal(t, tt.status, denied.StatusCode)
				require.Equal(t, tt.message, denied.Message)
				return
			}
			var returned struct {
				APIToken  string `json:"api_token"`
				ExpiresAt int64  `json:"expires_at"`
				TokenType string `json:"token_type"`
			}
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &returned))
			require.Equal(t, "Bearer", returned.TokenType)
			claims := jwt.MapClaims{}
			_, err = jwt.ParseWithClaims(returned.APIToken, claims, func(*jwt.Token) (any, error) {
				return devtoken.DecodeKey(signing), nil
			}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(devtoken.Issuer))
			require.NoError(t, err)
			require.Equal(t, id.String(), claims["sub"])
			require.Equal(t, actor.String(), claims["alkemio_actor_id"])
			require.Equal(t, true, claims["non_interactive_login"])
			exp, err := claims.GetExpirationTime()
			require.NoError(t, err)
			require.Equal(t, returned.ExpiresAt, exp.Unix())
			issued, err := claims.GetIssuedAt()
			require.NoError(t, err)
			require.NotNil(t, issued)
			require.EqualValues(t, cfg.TokenTTLS, exp.Unix()-issued.Unix())
		})
	}
}
