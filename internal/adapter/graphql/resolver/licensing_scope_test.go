package resolver

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestNewAuthzPlanScopeWire(t *testing.T) {
	for _, tc := range []struct {
		scope app.AuthorizationEntityType
		wire  string
	}{
		{"account", `"ACCOUNT"`},
		{"space", `"SPACE"`},
	} {
		t.Run(string(tc.scope), func(t *testing.T) {
			plan := mapAppPlan(&app.Plan{Scope: tc.scope})
			var encoded bytes.Buffer
			plan.Scope.MarshalGQL(&encoded)
			require.Equal(t, tc.wire, encoded.String())
		})
	}
}
