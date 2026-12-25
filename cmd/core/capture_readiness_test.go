package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

type failingCaptureSource struct{ err error }

func (s failingCaptureSource) Check(context.Context) (time.Time, error) { return time.Time{}, s.err }
func (failingCaptureSource) Next(context.Context) (*app.IdentityCaptureHint, error) {
	return nil, nil
}
func (failingCaptureSource) Ack(context.Context, uuid.UUID, []int64) (int64, error) { return 0, nil }
func (failingCaptureSource) Wait(context.Context) error                             { return nil }

// A capture failure, whether a lost database connection or a missing capture, never stops Core serving HTTP; each
// failed pass is logged with its stage and error class and retried.
func TestIdentityCaptureFailureKeepsCoreServing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		level   zapcore.Level
		class   string
		details string
	}{
		{"recoverable interruption", &pgconn.PgError{Code: "08006"}, zapcore.WarnLevel, "database interrupted",
			"identity capture poll readiness: PostgreSQL SQLSTATE 08006"},
		{"failed readiness", logging.Diagnostic("capture is missing or mismatched").Wrap(errors.New("function")),
			zapcore.ErrorLevel, "other", "identity capture poll readiness: capture is missing or mismatched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.InfoLevel)
			runtime := &identityCaptureRuntime{config: config.IdentityCapture{PollInterval: 5 * time.Millisecond},
				service: &app.IdentityCaptureService{Source: failingCaptureSource{tc.err}, Logger: zap.New(core),
					Repository: struct{ app.IdentityCaptureRepository }{}, Identities: struct{ app.IdentityCaptureProvider }{}}}
			ctx, cancel := context.WithCancel(t.Context())
			served, address := make(chan error, 1), make(chan string, 1)
			go func() {
				served <- runtime.serve(ctx, func(ctx context.Context) error {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusNoContent)
					}))
					defer server.Close()
					address <- server.URL
					<-ctx.Done()
					return nil
				})
			}()
			url := <-address

			require.Eventually(t, func() bool { return logs.FilterLevelExact(tc.level).Len() >= 3 }, 5*time.Second, time.Millisecond,
				"each failed pass is retried and logged")
			select {
			case err := <-served:
				t.Fatalf("serving ended on a capture failure: %v", err)
			default:
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
			require.NoError(t, err)
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusNoContent, response.StatusCode)
			entry := logs.FilterLevelExact(tc.level).All()[0]
			require.Equal(t, tc.class, entry.ContextMap()["class"])
			require.Equal(t, tc.details, entry.ContextMap()["error"])

			cancel()
			require.NoError(t, <-served)
		})
	}
}
