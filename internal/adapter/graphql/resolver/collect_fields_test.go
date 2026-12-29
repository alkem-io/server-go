package resolver

import (
	"slices"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
)

// gqlgen caches CollectFields for the request by a selection set's backing-array address and length, and keeps nothing
// alive at that address. A set a collector merges dies after the call, and the allocator gives its array to the next set
// of that size (#443). One array reused for two sets is that reuse without waiting for a GC.
func TestSelectionCollectorsAnswerASetAtAReusedAddress(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	document, errs := gqlparser.LoadQueryWithRules(schema, `{
 a: node(id:"00000000-0000-0000-0000-000000000001"){id ... on Document{docType preview{url}}}
 b: node(id:"00000000-0000-0000-0000-000000000001"){entityType ... on Document{role}}}`, nil)
	require.Empty(t, errs)
	operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0]}
	root := document.Operations[0].SelectionSet
	reused := slices.Clone(root[0].(*ast.Field).SelectionSet)
	require.Subset(t, nodeSelection(operation, reused).Fields, []string{"id", "docType", "preview"})

	copy(reused, root[1].(*ast.Field).SelectionSet) // a later set at the dead set's address
	fields := nodeSelection(operation, reused).Fields
	require.Subset(t, fields, []string{"entityType", "role"})
	require.NotContains(t, fields, "preview")
	// a collector's entry for the old set must not answer gqlgen's own later collection of the new one
	rendered := make([]string, 0, len(reused))
	for _, field := range graphql.CollectFields(operation, reused, pageRowTypes) {
		rendered = append(rendered, field.Name)
	}
	require.Equal(t, []string{"entityType", "role"}, rendered)
}
