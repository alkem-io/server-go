package scope_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestViewResultCapabilityAuditMatchesPinnedPGX(t *testing.T) {
	module, err := os.ReadFile("../../../../go.mod")
	require.NoError(t, err)
	found := false
	for _, line := range strings.Split(string(module), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && fields[0] == "github.com/jackc/pgx/v5" {
			found = true
			require.Equal(t, []string{"github.com/jackc/pgx/v5", "v5.13.0"}, fields, "redo the scope View result-capability audit before changing pgx")
		}
	}
	require.True(t, found, "redo the scope View result-capability audit: pinned pgx dependency missing")
}
