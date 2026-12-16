package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func TestGraphQLRequestTiming(t *testing.T) {
	t.Parallel()
	url := config.IntegrationDatabaseURL()
	require.NotEmpty(t, url, "DATABASE_URL required")
	settings, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	settings.MaxConns = 1
	settings.ConnConfig.Tracer = postgres.QueryTracer(true)
	pool, err := pgxpool.NewWithConfig(t.Context(), settings)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(t.Context()))

	schema := generated.NewExecutableSchema(generated.Config{Resolvers: timingRoot{pool: pool}})
	for _, tc := range []struct {
		service        string
		switchOn, want bool
	}{{"core", true, true}, {"core", false, false}, {"file", true, false}} {
		t.Run(tc.service, func(t *testing.T) {
			var output bytes.Buffer
			server := logging.HTTP(logging.New(&output, tc.service, logging.Settings{RequestTiming: tc.switchOn}), false)(
				adapter.NewServer(schema, false, false))
			req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(
				`{"query":"query NativeRouteResolution { viewer { __typename } }","variables":{"private":"variable-private@example.test"}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(logging.RequestHeader, "raw-private-request")
			stats := &app.SQLStats{}
			w := httptest.NewRecorder()
			server.ServeHTTP(w, req.WithContext(app.WithSQLStats(req.Context(), stats)))
			require.Equal(t, http.StatusOK, w.Code)
			require.JSONEq(t, `{"data":{"viewer":{"__typename":"Viewer"}}}`, w.Body.String())
			queries, dbTime := stats.Snapshot()
			require.Equal(t, 3, queries)
			require.Positive(t, dbTime)

			var record struct {
				RequestID     uuid.UUID
				OperationName string
				Timing        *struct {
					PoolAcquireMs, GraphqlExecutionMs, ResolverGoMs, ResponseEncodingMs, BatchMs float64
					Statements                                                                   []struct {
						Name, Preparation    string
						PrepareMs, ExecuteMs float64
						Rows                 int64
					}
				}
			}
			require.NoError(t, json.Unmarshal(output.Bytes(), &record))
			require.NotEqual(t, uuid.Nil, record.RequestID)
			require.Equal(t, "NativeRouteResolution", record.OperationName)
			require.NotContains(t, output.String(), "private@example.test")
			require.NotContains(t, output.String(), "raw-private-request")
			if !tc.want {
				require.Nil(t, record.Timing)
				return
			}
			timing := record.Timing
			require.NotNil(t, timing)
			require.Positive(t, timing.PoolAcquireMs)
			require.Positive(t, timing.GraphqlExecutionMs)
			require.Positive(t, timing.ResponseEncodingMs)
			require.Positive(t, timing.ResolverGoMs)
			require.Less(t, timing.ResolverGoMs, timing.GraphqlExecutionMs)
			require.Positive(t, timing.BatchMs)
			require.Len(t, timing.Statements, 3)
			for i, stmt := range timing.Statements {
				require.Equal(t, []string{"TimingProbe", "TimingProbe", "TimingBatch"}[i], stmt.Name)
				require.Equal(t, []string{"first_use", "cached_statement", "batch"}[i], stmt.Preparation)
				require.Positive(t, stmt.ExecuteMs)
				require.EqualValues(t, 1, stmt.Rows)
			}
			require.Positive(t, timing.Statements[0].PrepareMs)
			require.Zero(t, timing.Statements[1].PrepareMs)
		})
	}
}

type timingRoot struct {
	generated.ResolverRoot
	pool *pgxpool.Pool
}

type timingQuery struct {
	generated.QueryResolver
	pool *pgxpool.Pool
}

func (r timingRoot) Query() generated.QueryResolver { return timingQuery{pool: r.pool} }

func (r timingQuery) Viewer(ctx context.Context) (*model.Viewer, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	const query = "-- name: TimingProbe :one\nSELECT length($1::text)"
	var length int
	for range 2 {
		if err := r.pool.QueryRow(ctx, query, "arg-private@example.test").Scan(&length); err != nil {
			return nil, err
		}
	}
	var batch pgx.Batch
	batch.Queue("-- name: TimingBatch :one\nSELECT length($1::text)", "batch-private@example.test")
	results := r.pool.SendBatch(ctx, &batch)
	if err := results.Close(); err != nil {
		return nil, err
	}
	return &model.Viewer{}, nil
}
