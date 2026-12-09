package graphql_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/domain"
)

// A unit of work ended by the transaction bound is retryable and admitted nothing: clients see UNAVAILABLE, not a server fault.
func TestTransactionTimeoutIsReportedAsUnavailable(t *testing.T) {
	t.Parallel()
	err := adapter.ErrorPresenter(context.Background(), fmt.Errorf("transaction: %w", domain.ErrUnavailable))
	require.Equal(t, "UNAVAILABLE", err.Extensions["code"])
}
