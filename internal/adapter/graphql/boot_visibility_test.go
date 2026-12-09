package graphql_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
)

func TestSpaceFieldsCannotBypassVisibilityGate(t *testing.T) {
	t.Parallel()
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()}).Schema()
	for _, field := range schema.Types["Space"].Fields {
		if field.Name == "__typename" {
			continue
		}
		require.NotNil(t, field.Directives.ForName("spaceField"), "Space.%s must use the declared field gate", field.Name)
	}
}
