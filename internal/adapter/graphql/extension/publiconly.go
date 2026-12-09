package extension

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// PublicOnly restricts the public mount to the unauthenticated Configuration
// surface: the only top-level selection allowed is `config`
// (plus __typename). Everything else — including introspection — belongs to
// the private mount. Enforced on the PARSED operation, not on names in the
// raw payload.
type PublicOnly struct{}

var _ interface {
	graphql.HandlerExtension
	graphql.OperationInterceptor
} = PublicOnly{}

func (PublicOnly) ExtensionName() string                   { return "PublicOnly" }
func (PublicOnly) Validate(graphql.ExecutableSchema) error { return nil }

func (PublicOnly) InterceptOperation(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
	oc := graphql.GetOperationContext(ctx)
	if oc.Operation == nil || oc.Operation.Operation != ast.Query {
		return errorResponse("public endpoint serves queries only")
	}
	for _, sel := range oc.Operation.SelectionSet {
		field, ok := sel.(*ast.Field)
		if !ok {
			return errorResponse("public endpoint does not allow fragments at the root")
		}
		if field.Name != "config" && field.Name != "__typename" {
			return errorResponse("operation not available on the public endpoint")
		}
	}
	return next(ctx)
}

func errorResponse(msg string) graphql.ResponseHandler {
	return func(_ context.Context) *graphql.Response {
		return &graphql.Response{Errors: gqlerror.List{{Message: msg, Extensions: map[string]any{"code": "FORBIDDEN_OPERATION"}}}}
	}
}
