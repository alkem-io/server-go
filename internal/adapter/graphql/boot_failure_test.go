package graphql_test

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestBootRejectsInvalidPaginationBeforeReadingData(t *testing.T) {
	t.Parallel()
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	server := adapter.NewServer(schema, false, false)
	for _, args := range []string{"first:0", "first:501", `after:"!"`, fmt.Sprintf("after:%q", base64.RawURLEncoding.EncodeToString([]byte(`{}`)))} {
		result := contractRequest(t, server, fmt.Sprintf(`{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},%s){edges{node{id}}}}`, args))
		require.Nil(t, result.Data)
		require.Len(t, result.Errors, 1)
		require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code)
	}
}

func TestBootDatabaseOutageIsAnErrorForSpaces(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	pool.Close()
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	result := contractRequest(t, explorerNativeHandler(store), `{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:10){edges{node{id}}}}`)
	require.Nil(t, result.Data)
	require.Len(t, result.Errors, 1)
	require.Equal(t, "INTERNAL", result.Errors[0].Extensions.Code)
	require.Equal(t, "internal error", result.Errors[0].Message)
}
