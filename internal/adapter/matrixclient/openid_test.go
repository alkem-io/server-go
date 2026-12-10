package matrixclient

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

func TestMatrixOpenIDUsesOnlyTheAuthenticatedUser(t *testing.T) {
	auth, provider := newAuthFixture()
	ids := MatrixIDs{Server: "example.test"}
	tokens, err := NewSyncTokens(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	calling := CallProtocol{Tokens: tokens, MatrixCalling: config.MatrixCalling{LiveKitServiceURL: "https://rtc.example.test/jwt"}}
	router := chi.NewRouter()
	calling.PublicRoutes(router, ids)
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: calling.clientRoutes(ids)})
	request := func(method, path string, authenticated bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if authenticated {
			r.Header.Set("Authorization", "Bearer matrix-session")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	mxid := ids.User(provider.principal.EffectiveID)
	issuePath := func(user string) string {
		return "/_matrix/client/v3/user/" + url.PathEscape(user) + "/openid/request_token"
	}
	verifyPath := "/_matrix/federation/v1/openid/userinfo"
	w := request(http.MethodPost, issuePath(mxid), false)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	for _, foreign := range []string{ids.User(uuid.New()), "@" + provider.principal.EffectiveID.String() + ":foreign.test"} {
		w = request(http.MethodPost, issuePath(foreign), true)
		require.Equal(t, http.StatusForbidden, w.Code)
	}
	w = request(http.MethodPost, issuePath(mxid), true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var issued struct {
		AccessToken      string `json:"access_token"`
		TokenType        string `json:"token_type"`
		MatrixServerName string `json:"matrix_server_name"`
		ExpiresIn        int    `json:"expires_in"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &issued))
	require.NotEmpty(t, issued.AccessToken)
	require.NotEqual(t, "matrix-session", issued.AccessToken)
	require.Equal(t, "Bearer", issued.TokenType)
	require.Equal(t, ids.Server, issued.MatrixServerName)
	require.Equal(t, 300, issued.ExpiresIn)
	w = request(http.MethodGet, verifyPath+"?access_token="+url.QueryEscape(issued.AccessToken), false)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"sub":"`+mxid+`"}`, w.Body.String())

	w = request(http.MethodGet, verifyPath, true)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Contains(t, w.Body.String(), "M_MISSING_TOKEN")
	expired, err := tokens.seal(tokenOpenID, openIDClaims{provider.principal.EffectiveID, ids.Server, time.Now().Add(-time.Second).Unix()})
	require.NoError(t, err)
	foreign, err := tokens.seal(tokenOpenID, openIDClaims{provider.principal.EffectiveID, "foreign.test", time.Now().Add(time.Minute).Unix()})
	require.NoError(t, err)
	filter, err := tokens.SealFilter(provider.principal.EffectiveID, classicFilter{})
	require.NoError(t, err)
	for _, token := range []string{"A" + issued.AccessToken[1:], expired, foreign, filter, issued.AccessToken + "&access_token=duplicate"} {
		w = request(http.MethodGet, verifyPath+"?access_token="+token, false)
		require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "M_UNKNOWN_TOKEN")
	}
	w = request(http.MethodGet, "/.well-known/matrix/server", false)
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"m.server":"example.test:443"}`, w.Body.String())
	require.Equal(t, http.StatusNotFound, request(http.MethodGet, "/_matrix/federation/v1/version", false).Code)

	provider.principal.RequesterID = uuid.New()
	provider.grant.RequesterID = provider.principal.RequesterID
	w = request(http.MethodPost, issuePath(mxid), true)
	require.Equal(t, http.StatusForbidden, w.Code)
}
