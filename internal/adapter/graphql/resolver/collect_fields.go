package resolver

import (
	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
)

// collectParts collects a selection made of several of gqlgen's own selection sets: the document's, or a collected
// field's Selections, each alive for the request. gqlgen caches CollectFields for the request by a set's backing-array
// address and length and keeps nothing alive there, so a set joined here would die after the call and the next set at
// its address would be answered with its fields (#443). Each part goes through the cache on its own and the fields are
// joined in order; a response key selected in two parts appears once for each.
func collectParts(operation *graphql.OperationContext, parts []ast.SelectionSet, satisfies []string) []graphql.CollectedField {
	if len(parts) == 1 {
		return graphql.CollectFields(operation, parts[0], satisfies)
	}
	fields := make([]graphql.CollectedField, 0, len(parts))
	for _, part := range parts {
		fields = append(fields, graphql.CollectFields(operation, part, satisfies)...)
	}
	return fields
}
