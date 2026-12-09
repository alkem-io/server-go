package trust_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/trust"
	"github.com/alkem-io/server-go/internal/domain"
)

// TestVerifyFailsWithoutAReachableGateway: a malformed origin never sends, and an unreachable gateway is UNAVAILABLE; the
// gateway's answers are witnessed through core's verifyAttestation (cmd/core/signing_test.go).
func TestVerifyFailsWithoutAReachableGateway(t *testing.T) {
	_, _, err := trust.New("http://bad\x7fhost").Verify(t.Context(), uuid.New())
	require.Error(t, err)
	_, _, err = trust.New("http://127.0.0.1:1").Verify(t.Context(), uuid.New())
	require.ErrorIs(t, err, domain.ErrUnavailable)
}
