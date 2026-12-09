package resolver

import (
	"encoding/json"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/app"
)

func TestAuthorizationReadPathsCollectSchemaNames(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: &Resolver{}}).Schema()
	query, errs := gqlparser.LoadQueryWithRules(schema, `query($include:Boolean!){node(id:"00000000-0000-0000-0000-000000000001"){
 ...on Agent{account{create:canCreate{kind} host{...Memberships}}}
 ...on User{...Memberships orgs:organizations @include(if:$include){organization{id}}}
 }} fragment Memberships on User{joined:memberships{space{id}}}`, nil)
	require.Empty(t, errs)
	for _, include := range []bool{false, true} {
		operation := &graphql.OperationContext{Doc: query, Operation: query.Operations[0], Variables: map[string]any{"include": include}}
		ctx := graphql.WithOperationContext(t.Context(), operation)
		fields, err := collectBootFields(ctx, query.Operations[0].SelectionSet[0].(*ast.Field).SelectionSet)
		require.NoError(t, err)
		want := []app.AuthorizationReadPath{
			{Path: []app.AuthorizationReadField{"account"}},
			{Path: []app.AuthorizationReadField{"account", "canCreate"}},
			{Path: []app.AuthorizationReadField{"account", "host"}},
			{Path: []app.AuthorizationReadField{"account", "host", "memberships"}},
			{Path: []app.AuthorizationReadField{"memberships"}},
		}
		if include {
			want = append(want, app.AuthorizationReadPath{Path: []app.AuthorizationReadField{"organizations"}})
		}
		require.ElementsMatch(t, want, fields.ActorPublicPaths)
		all := actorPublicPaths(ctx, query.Operations[0].SelectionSet[0].(*ast.Field).SelectionSet, nil)
		require.Contains(t, all, app.AuthorizationReadPath{Path: []app.AuthorizationReadField{"account", "canCreate"}})
		require.Contains(t, all, app.AuthorizationReadPath{Path: []app.AuthorizationReadField{"account", "host", "memberships"}})
		encoded, err := json.Marshal(fields)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "ActorPublicPaths")
	}
}
