// Package extension carries gqlgen handler extensions.
package extension

import (
	"context"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/app"
)

// SQLStats seeds a fresh request-scoped collector before the operation runs
// and emits `extensions: { sqlQueries, dbTimeMs }` on the response.
// Installed in dev/bench mode only; the pgx tracer is a no-op without the
// collector in context.
type SQLStats struct{}

var _ interface {
	graphql.HandlerExtension
	graphql.OperationInterceptor
	graphql.ResponseInterceptor
} = SQLStats{}

func (SQLStats) ExtensionName() string                   { return "SQLStats" }
func (SQLStats) Validate(graphql.ExecutableSchema) error { return nil }

func (SQLStats) InterceptOperation(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
	return next(app.WithSQLStats(ctx, &app.SQLStats{}))
}

func (SQLStats) InterceptResponse(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	resp := next(ctx)
	stats := app.SQLStatsFrom(ctx)
	if resp == nil || stats == nil {
		return resp
	}
	queries, dbTime := stats.Snapshot()
	if resp.Extensions == nil {
		resp.Extensions = map[string]any{}
	}
	resp.Extensions["sqlQueries"] = queries
	resp.Extensions["sqlControls"] = stats.Controls()
	resp.Extensions["dbTimeMs"] = float64(dbTime.Microseconds()) / 1000.0
	return resp
}
