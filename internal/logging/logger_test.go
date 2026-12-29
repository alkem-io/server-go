package logging_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

func TestJSONUsesLegacyFieldsAndSuppressesRequestMaterial(t *testing.T) {
	var output bytes.Buffer
	logger := logging.New(&output, "file", logging.Settings{Level: zap.DebugLevel})
	logger.With(zap.String("cookie", "private-cookie")).Debug("storage failed",
		zap.Error(errors.New("private-body")), zap.String("path", "/private-name"), zap.String("query", "StaticQuery"))
	var record map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &record))
	require.Len(t, bytes.Split(bytes.TrimSpace(output.Bytes()), []byte{'\n'}), 1)
	stamp, ok := record["timestamp"].(string)
	require.True(t, ok)
	_, err := time.Parse("2006-01-02T15:04:05.000Z", stamp)
	require.NoError(t, err)
	require.Equal(t, "alkemio-server", record["label"])
	require.Equal(t, "file-manager", record["context"])
	require.Equal(t, "file", record["service"])
	require.Equal(t, "debug", record["level"])
	require.Equal(t, "storage failed", record["message"])
	require.Equal(t, "*errors.errorString", record["exceptionName"])
	require.Equal(t, "StaticQuery", record["query"])
	for _, forbidden := range []string{"private-cookie", "private-body", "private-name"} {
		require.NotContains(t, output.String(), forbidden)
	}
}

func TestAccessSettingLeavesDiagnosticLevelAlone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		accessLog bool
	}{{"default", false}, {"always", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := logging.New(&output, "core", logging.Settings{Level: zap.ErrorLevel, AccessLog: tc.accessLog})
			logging.HTTP(logger, false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				logging.Logger(r.Context()).Info("ordinary info")
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/alive", nil))
			logger.Error("ordinary error")
			require.NotContains(t, output.String(), "ordinary info")
			require.Contains(t, output.String(), "ordinary error")
			require.Equal(t, tc.accessLog, bytes.Contains(output.Bytes(), []byte("request completed")))
		})
	}
	var console bytes.Buffer
	logging.New(&console, "collaboration", logging.Settings{Format: "console"}).Info("listener running")
	require.Contains(t, console.String(), "collaboration")
	require.Contains(t, console.String(), "listener running")
	require.False(t, json.Valid(console.Bytes()))
}

func TestLogFieldsExcludePIIAndKeepOpaqueUUIDs(t *testing.T) {
	for _, service := range []string{"core", "file", "collaboration"} {
		t.Run(service, func(t *testing.T) {
			var output bytes.Buffer
			actor, trace, failure := uuid.New(), uuid.New(), uuid.New()
			callerID := uuid.NewString()
			logger := logging.New(&output, service, logging.Settings{Level: zap.DebugLevel})
			ip := netip.MustParseAddr("192.0.2.34")
			logger.With(zap.String("email", "private-person@example.test"), zap.Stringer("clientIP", ip)).Debug("request refused",
				zap.String("name", "Private Person"), zap.String("phone", "+12025550123"), zap.String("token", "private-token"),
				zap.String("remoteAddr", ip.String()), zap.String("actorId", callerID), zap.String("requestId", "caller-request-id"),
				zap.Stringer("actorID", actor), zap.Stringer("correlationId", trace), zap.Stringer("errorId", failure))
			var record map[string]any
			require.NoError(t, json.Unmarshal(output.Bytes(), &record))
			for _, secret := range []string{"private-person@example.test", "192.0.2.34", "Private Person", "+12025550123", "private-token", callerID, "caller-request-id"} {
				require.NotContains(t, output.String(), secret)
			}
			require.Equal(t, actor.String(), record["actorId"])
			require.NotContains(t, record, "actorID")
			require.Equal(t, trace.String(), record["correlationId"])
			require.Equal(t, failure.String(), record["errorId"])
		})
	}
}

func TestLogDiagnosticFieldsRespectTheirContract(t *testing.T) {
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	logger.Error("oidc callback rejected", zap.String("reason", "state_mismatch"))
	logger.Error("graphql request failed", zap.String("phase", "unclassified"), zap.String("operationType", "unclassified"),
		zap.String("operationName", strings.Repeat("x", 129)), zap.String("validationRule", strings.Repeat("x", 129)),
		zap.String("operationFields", strings.Repeat("x", 513)), zap.String("queryShape", strings.Repeat("x", 513)),
		zap.String("reason", "private@example.test"))
	logger.Info("file server listening", zap.String("listener", "internal"), zap.Int("port", 8443))
	logger.Info("file server listening", zap.String("listener", "private@example.test"))
	require.Contains(t, output.String(), `"reason":"state_mismatch"`)
	require.Contains(t, output.String(), `"listener":"internal","port":8443`)
	for _, omitted := range []string{"private@example.test", "phase", "operationName", "operationType", "operationFields", "queryShape", "validationRule"} {
		require.NotContains(t, output.String(), omitted)
	}
}

func TestStandardDiagnosticsWithPersonalDataAreDiscarded(t *testing.T) {
	original := log.Writer()
	t.Cleanup(func() { log.SetOutput(original) })
	var standard, structured bytes.Buffer
	log.SetOutput(&standard)
	logging.DiscardStandardLogs()
	log.Print("http: panic serving 192.0.2.34: private-person@example.test")
	logging.New(&structured, "core", logging.Settings{}).Error("request failed")
	require.Empty(t, standard.String())
	require.Contains(t, structured.String(), `"message":"request failed"`)
}
