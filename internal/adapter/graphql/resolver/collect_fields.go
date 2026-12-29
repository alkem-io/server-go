package resolver

import (
	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
)

// collectFields is graphql.CollectFields without the request's cache. gqlgen keys that cache by a selection set's
// backing-array address and length and keeps nothing alive there, so a set merged here dies after the call and the
// next set of its size at that address, ours or gqlgen's own, is answered with the dead set's fields (#443). The cache
// of a context made for the call lives as long as the call; collection reads only the document and the variables.
func collectFields(operation *graphql.OperationContext, selections ast.SelectionSet, satisfies []string) []graphql.CollectedField {
	return graphql.CollectFields(&graphql.OperationContext{Doc: operation.Doc, Variables: operation.Variables}, selections, satisfies) //nolint:forbidigo // the call's own cache
}
