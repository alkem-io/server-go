package extension

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

type RequestContext struct{}

var _ interface {
	graphql.HandlerExtension
	graphql.OperationInterceptor
	graphql.ResponseInterceptor
} = RequestContext{}

func (RequestContext) ExtensionName() string                   { return "RequestContext" }
func (RequestContext) Validate(graphql.ExecutableSchema) error { return nil }

func (RequestContext) InterceptOperation(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
	response := next(ctx)
	return func(ctx context.Context) *graphql.Response {
		return admittedRequestContext(ctx, response(ctx))
	}
}

func (RequestContext) InterceptResponse(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	return admittedRequestContext(ctx, next(ctx))
}

func admittedRequestContext(ctx context.Context, response *graphql.Response) *graphql.Response {
	actor := app.ActorFrom(ctx)
	if response == nil || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil {
		return response
	}
	if response.Extensions == nil {
		response.Extensions = map[string]any{}
	}
	response.Extensions["requestContext"] = struct {
		Requester uuid.UUID `json:"requester"`
		Effective uuid.UUID `json:"effective"`
		Anonymous bool      `json:"anonymous"`
	}{actor.Requester, actor.Effective, actor.Anonymous}
	return response
}
