package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
)

func TestNonInteractiveBearerSessionAndRejectionMatrix(t *testing.T) {
	const key = "0000000000000000000000000000000000000000000000000000000000000000"
	actor := uuid.New()
	subject := uuid.New()
	issued := time.Now().Add(-time.Minute).Unix()
	for _, tc := range []struct {
		name      string
		mutate    func(jwt.MapClaims)
		valid     bool
		hasIssued bool
	}{
		{"valid", func(jwt.MapClaims) {}, true, true},
		{"Kratos subject", func(c jwt.MapClaims) { c["sub"] = subject.String() }, true, true},
		{"development tool subject", func(c jwt.MapClaims) { c["sub"] = actor.String() }, true, true},
		{"invalid subject", func(c jwt.MapClaims) { c["sub"] = "bad" }, false, false},
		{"no issued claim", func(c jwt.MapClaims) { delete(c, "iat") }, true, false},
		{"invalid issued claim", func(c jwt.MapClaims) { c["iat"] = "yesterday" }, false, false},
		{"missing marker", func(c jwt.MapClaims) { delete(c, claimMarker) }, false, false},
		{"invalid actor", func(c jwt.MapClaims) { c[claimActorID] = "bad" }, false, false},
		{"expired", func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }, false, false},
		{"wrong issuer", func(c jwt.MapClaims) { c["iss"] = "unknown" }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{"iss": devtoken.Issuer, "iat": issued, "exp": time.Now().Add(time.Hour).Unix(), claimMarker: true, claimActorID: actor.String()}
			tc.mutate(claims)
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(devtoken.DecodeKey(key))
			require.NoError(t, err)
			var got app.ActorContext
			handler := Auth(AuthConfig{Dev: config.NonInteractive{Enabled: true, SigningKey: key}, Resolve: func(ctx context.Context, actorID, kratosID uuid.UUID) (app.ActorContext, error) {
				bound := app.ActorFrom(ctx)
				require.Equal(t, actorID, bound.Requester)
				require.Equal(t, actorID, bound.Effective)
				require.Equal(t, kratosID, bound.KratosID)
				return bound, nil
			}}, zap.NewNop(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = app.ActorFrom(r.Context()) }))
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if !tc.valid {
				require.Equal(t, http.StatusUnauthorized, response.Code)
				require.Equal(t, app.ActorContext{}, got, "invalid credentials must not reach the handler")
				return
			}
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, actor, got.Effective)
			if claims["sub"] == subject.String() {
				require.Equal(t, subject, got.KratosID)
			} else {
				require.Equal(t, uuid.Nil, got.KratosID)
			}
			require.True(t, got.Authentication.Authenticated)
			require.False(t, got.Authentication.Fresh)
			require.Equal(t, []string{"bearer"}, got.Authentication.AuthMethods)
			if tc.hasIssued {
				require.Equal(t, issued, got.Authentication.IssuedAt.Unix())
			} else {
				require.Nil(t, got.Authentication.IssuedAt)
			}
		})
	}
}
