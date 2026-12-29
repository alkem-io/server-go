package resolver

import (
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/app"
)

// A hosted row already on the page answers what a late hosted selects, its parent, host, leads, curated hub items and reference paths included: the
// late read of a row the page already holds is skipped, so the page's own selection must carry them.
func TestOwnerHostedSelectionCarriesParentsHostAndLeads(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	document, errs := gqlparser.LoadQueryWithRules(schema, `{node(id:"00000000-0000-0000-0000-000000000001"){
 ... on Space{host{... on Organization{account{hosted{spaces{id parent{id} host{id} leads{id}} homepages{id curated{role}}}}}}}}}`, nil)
	require.Empty(t, errs)
	operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0]}
	host := selectedChildren(operation, []ast.SelectionSet{document.Operations[0].SelectionSet[0].(*ast.Field).SelectionSet}, "host")
	var selection app.SpaceSelection
	selectOwnerAccount(operation, "host", &selection, host...)
	require.True(t, selection.Parents)
	require.True(t, selection.Host)
	require.True(t, selection.Leads)
	require.True(t, selection.HubCurated)
	require.Contains(t, selection.ReferencePaths, "host.id")
}
