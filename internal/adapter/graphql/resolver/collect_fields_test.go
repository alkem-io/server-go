package resolver

import (
	goast "go/ast"
	"go/types"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"golang.org/x/tools/go/packages"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
)

// gqlgen caches CollectFields for the request by a selection set's backing-array address and length, and keeps nothing
// alive at that address. A set built here dies after its call while the cache still answers its address, so after a GC
// another set placed there is answered with the dead set's fields (#443). The resolvers therefore collect only sets gqlgen
// keeps alive for the request, always through the request's own cache: no code here builds a selection set or an
// operation context.
func TestResolversBuildNoSelectionSet(t *testing.T) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedSyntax}, ".")
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	require.Empty(t, pkgs[0].Errors)
	info, built := pkgs[0].TypesInfo, []string{}
	for _, file := range pkgs[0].Syntax {
		goast.Inspect(file, func(node goast.Node) bool {
			switch expr := node.(type) {
			case *goast.CallExpr, *goast.CompositeLit:
				switch typ := info.TypeOf(expr.(goast.Expr)).(type) {
				case *types.Named:
					if buildsCollectionInput(typ.Obj()) {
						built = append(built, pkgs[0].Fset.Position(expr.Pos()).String())
					}
				case *types.Slice: // an unnamed []ast.Selection is assignable to ast.SelectionSet
					if elem, ok := typ.Elem().(*types.Named); ok && elem.Obj().Pkg() != nil &&
						elem.Obj().Pkg().Path()+"."+elem.Obj().Name() == "github.com/vektah/gqlparser/v2/ast.Selection" {
						built = append(built, pkgs[0].Fset.Position(expr.Pos()).String())
					}
				}
			}
			return true
		})
	}
	require.Empty(t, built)
}

func buildsCollectionInput(name *types.TypeName) bool {
	if name.Pkg() == nil { // error and the other universe types
		return false
	}
	switch name.Pkg().Path() + "." + name.Name() {
	case "github.com/vektah/gqlparser/v2/ast.SelectionSet", "github.com/99designs/gqlgen/graphql.OperationContext":
		return true
	}
	return false
}

// A merge lists the sets gqlgen's request cache returned, the very arrays the cache keeps alive, never a copy of them.
func TestMergesListTheRequestCachesOwnSets(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	document, errs := gqlparser.LoadQueryWithRules(schema, `{subtree(root:"00000000-0000-0000-0000-000000000001",maxDepth:1){
 edges{node{id ... on Post{content{... on DocumentContent{document{id docType}}}}}}}}`, nil)
	require.Empty(t, errs)
	operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0]}
	subtree := document.Operations[0].SelectionSet[0].(*ast.Field).SelectionSet
	collectedOnly := func(set ast.SelectionSet, satisfies []string, name string) graphql.CollectedField {
		fields := graphql.CollectFields(operation, set, satisfies)
		require.Len(t, fields, 1)
		require.Equal(t, name, fields[0].Name)
		return fields[0]
	}
	node := collectedOnly(collectedOnly(subtree, nil, "edges").Selections, nil, "node")
	nodes := edgeNodes(operation, subtree)
	require.Len(t, nodes, 1)
	require.Same(t, &node.Selections[0], &nodes[0][0])

	content := selectedChildren(operation, nodes, "content")
	require.Len(t, content, 1)
	var post graphql.CollectedField
	for _, field := range graphql.CollectFields(operation, node.Selections, nil) {
		if field.Name == "content" {
			post = field
		}
	}
	require.Same(t, &post.Selections[0], &content[0][0])

	arm := contentArmSelection(operation, "DocumentContent", "document", content...)
	require.Len(t, arm, 1)
	require.Same(t, &collectedOnly(content[0], []string{"DocumentContent"}, "document").Selections[0], &arm[0][0])
}

// Two aliased selections of one field are two parts; their fields are read together, as when they were one merged set.
func TestPartsReadTheUnionOfAliasedSelections(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	document, errs := gqlparser.LoadQueryWithRules(schema, `{node(id:"00000000-0000-0000-0000-000000000001"){... on Post{
 a: content{... on DocumentContent{document{docType}}} b: content{... on DocumentContent{document{preview{url}}}}}}}`, nil)
	require.Empty(t, errs)
	operation := &graphql.OperationContext{Doc: document, Operation: document.Operations[0]}
	fields := nodeSelection(operation, document.Operations[0].SelectionSet[0].(*ast.Field).SelectionSet).Fields
	require.Subset(t, fields, []string{"content", "docType", "preview"})
}
