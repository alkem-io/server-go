package graphql_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestB1BudgetDocuments(t *testing.T) {
	t.Parallel()
	for _, query := range []string{
		explorerNativeQuery,
		`{a:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:10){edges{node{id about{displayName tagline} can{read}}} pageInfo{hasNextPage endCursor}}}`,
		`{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:10){edges{node{...Card}}}} fragment Card on Space{id entityType handle url depth status about{displayName tagline description} can{read}}`,
	} {
		require.Equal(t, testkit.QueryBudget{MaxSQL: 6, MaxMS: 100}, testkit.Budget(t, query))
	}
}
