package resolver

import (
	"slices"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/executor"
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

// collectFields gives collection a context holding only the request's document and variables. A gqlgen version whose
// collection reads another field of the operation context would answer differently from the request's own context here.
func TestCollectFieldsAnswersAsTheRequestContext(t *testing.T) {
	const query = `query($skip: Boolean!, $include: Boolean!) {
 node(id: "00000000-0000-0000-0000-000000000001") {
  id entityType @skip(if: $skip) ... on Document { docType @include(if: $include) about { displayName } } ...face } }
fragment face on Document { role preview @include(if: $include) { url } docType }`
	shapes := make([][]string, 0, 2)
	for _, variables := range []map[string]any{{"skip": true, "include": false}, {"skip": false, "include": true}} {
		operation, errs := executor.New(generated.NewExecutableSchema(generated.Config{})).
			CreateOperationContext(graphql.StartOperationTrace(t.Context()), &graphql.RawParams{Query: query, Variables: variables})
		require.Empty(t, errs)
		node := operation.Operation.SelectionSet[0].(*ast.Field).SelectionSet
		helper := collectedShape(func(set ast.SelectionSet, satisfies []string) []graphql.CollectedField {
			return collectFields(operation, set, satisfies)
		}, node, documentImplementors)
		request := collectedShape(func(set ast.SelectionSet, satisfies []string) []graphql.CollectedField {
			return graphql.CollectFields(operation, set, satisfies)
		}, node, documentImplementors)
		require.Equal(t, request, helper, variables)
		shapes = append(shapes, helper)
	}
	require.NotEqual(t, shapes[0], shapes[1], "the variables decide the selection")
}

// documentImplementors is the type list gqlgen renders a Document with.
var documentImplementors = []string{"Document", "Node"}

// collectedShape lists each collected field by alias and name, in order, with the fields collected under it.
func collectedShape(collect func(ast.SelectionSet, []string) []graphql.CollectedField, set ast.SelectionSet, satisfies []string) []string {
	shape := make([]string, 0, len(set))
	for _, field := range collect(set, satisfies) {
		shape = append(shape, field.Alias+":"+field.Name)
		for _, child := range collectedShape(collect, field.Selections, nil) {
			shape = append(shape, field.Alias+"."+child)
		}
	}
	return shape
}
