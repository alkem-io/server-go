package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func testKratosLogin(t *testing.T, handler http.Handler, ip netip.Addr, method, body, contentType, accept string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "/self-service/login?flow=test", strings.NewReader(body))
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Accept", accept)
	request.Header.Set("True-Client-Ip", "192.0.2.23")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request.WithContext(app.WithClientIP(t.Context(), ip)))
	return response
}

func TestLoginBackoffCountersAndProviderForwarding(t *testing.T) {
	redisAddress := config.IntegrationRedisAddr()
	require.NotEmpty(t, redisAddress, "REDIS_ADDR required")
	rdb := goredis.NewClient(&goredis.Options{Addr: redisAddress})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	backoff := app.LoginBackoff{Counters: redisadapter.NewLoginBackoffCounters(rdb)}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Provider-Saw-IP", r.Header.Get("True-Client-Ip"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusUnauthorized)
		_, err = w.Write(body)
		require.NoError(t, err)
	})
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	proxy := logging.HTTP(logger, false)(LoginBackoffProxy(backoff, upstream, logger))
	const form, api = "application/x-www-form-urlencoded", "application/json"
	t.Run("normalized identifier across login methods", func(t *testing.T) {
		ip := netip.MustParseAddr("198.51.100.1")
		const id = "login-test@example.test"
		require.NoError(t, backoff.Reset(t.Context(), id, ip))
		t.Cleanup(func() { _ = backoff.Reset(context.WithoutCancel(t.Context()), id, ip) })
		for i := range 10 {
			body := `{"method":"password","identifier":" Login-Test@Example.Test "}`
			contentType := api
			if i%2 == 1 {
				body, contentType = "method=passkey&identifier=login-test%40example.test", form
			}
			response := testKratosLogin(t, proxy, ip, http.MethodPost, body, contentType, api)
			require.Equal(t, http.StatusUnauthorized, response.Code)
			require.Equal(t, body, response.Body.String())
			require.Equal(t, ip.String(), response.Header().Get("Provider-Saw-IP"))
			if i == 0 {
				key := "login_backoff:id:" + id
				require.InDelta(t, 120, rdb.PTTL(t.Context(), key).Val().Seconds(), 1)
				require.True(t, rdb.Expire(t.Context(), key, time.Minute).Val())
			}
		}
		blocked := testKratosLogin(t, proxy, ip, http.MethodPost, "identifier=login-test%40example.test", form, "text/html")
		require.Equal(t, http.StatusSeeOther, blocked.Code)
		require.Regexp(t, `^/login\?lockout=true&retry_after=(5[0-9]|60)$`, blocked.Header().Get("Location"))
		errorID := blocked.Header().Get(logging.ErrorHeader)
		require.NoError(t, uuid.Validate(errorID))
		require.Contains(t, output.String(), `"code":"LOGIN_LOCKOUT","errorId":"`+errorID+`","status":303`)
		require.NoError(t, backoff.Reset(t.Context(), " LOGIN-TEST@EXAMPLE.TEST ", ip))
		allowed := testKratosLogin(t, proxy, ip, http.MethodPost, "identifier=login-test%40example.test", form, api)
		require.Equal(t, http.StatusUnauthorized, allowed.Code)
	})
	t.Run("IP-only attempts and non-POST routes", func(t *testing.T) {
		ip := netip.MustParseAddr("198.51.100.2")
		require.NoError(t, backoff.Reset(t.Context(), "", ip))
		t.Cleanup(func() { _ = backoff.Reset(context.WithoutCancel(t.Context()), "", ip) })
		for range 20 {
			get := testKratosLogin(t, proxy, ip, http.MethodGet, "", api, api)
			post := testKratosLogin(t, proxy, ip, http.MethodPost, `{"method":"oidc"}`, api, api)
			require.Equal(t, http.StatusUnauthorized, get.Code)
			require.Equal(t, http.StatusUnauthorized, post.Code)
		}
		blocked := testKratosLogin(t, proxy, ip, http.MethodPost, `{"method":"oidc"}`, api, api)
		require.Equal(t, http.StatusTooManyRequests, blocked.Code)
		require.Empty(t, blocked.Header().Get("Retry-After"))
		var body struct {
			Error struct {
				Code                    int
				Status, Reason, Message string
				ErrorID                 uuid.UUID
			}
		}
		require.NoError(t, json.Unmarshal(blocked.Body.Bytes(), &body))
		require.Equal(t, 429, body.Error.Code)
		require.Equal(t, "Too Many Requests", body.Error.Status)
		require.Equal(t, "ip", body.Error.Reason)
		require.Equal(t, "Too many login attempts from this address. Try again in 2 minutes.", body.Error.Message)
		require.NotEqual(t, uuid.Nil, body.Error.ErrorID)
		require.Equal(t, body.Error.ErrorID.String(), blocked.Header().Get(logging.ErrorHeader))
		require.Contains(t, output.String(), `"code":"LOGIN_LOCKOUT","errorId":"`+body.Error.ErrorID.String()+`","status":429`)
	})
	t.Run("longer remaining lockout and identifier on a tie", func(t *testing.T) {
		ip := netip.MustParseAddr("198.51.100.4")
		const id = "lockout-choice@example.test"
		t.Cleanup(func() { _ = backoff.Reset(context.WithoutCancel(t.Context()), id, ip) })
		for _, tc := range []struct {
			identifierTTL time.Duration
			reason        string
		}{{time.Minute, "ip"}, {90 * time.Second, "identifier"}} {
			_, err := rdb.TxPipelined(t.Context(), func(pipe goredis.Pipeliner) error {
				pipe.Set(t.Context(), "login_backoff:id:"+id, 10, tc.identifierTTL)
				pipe.Set(t.Context(), "login_backoff:ip:"+ip.String(), 20, 90*time.Second)
				return nil
			})
			require.NoError(t, err)
			lockout, err := backoff.Check(t.Context(), id, ip)
			require.NoError(t, err)
			require.NotNil(t, lockout)
			require.Equal(t, tc.reason, lockout.Reason)
		}
	})
	t.Run("counter outage leaves the provider check in place", func(t *testing.T) {
		closed := goredis.NewClient(&goredis.Options{Addr: redisAddress})
		require.NoError(t, closed.Close())
		outage := app.LoginBackoff{Counters: redisadapter.NewLoginBackoffCounters(closed)}
		provider := LoginBackoffProxy(outage, upstream, zap.NewNop())
		const body = `{"identifier":"login-test@example.test"}`
		response := testKratosLogin(t, provider, netip.MustParseAddr("198.51.100.3"), http.MethodPost, body, api, api)
		require.Equal(t, http.StatusUnauthorized, response.Code)
		require.Equal(t, body, response.Body.String())
	})
}
