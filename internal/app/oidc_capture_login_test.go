package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestOIDCLoginRequiresACapturedBinding(t *testing.T) {
	service, hydra, lookup := existingOIDC(t)
	service.Identities = nil
	lookup.err = domain.ErrNotFound
	redirect, err := prepareTestLogin(service, t.Context(), "challenge", "session-cookie")
	require.NoError(t, err)
	require.Equal(t, "rejected", redirect)
	require.Equal(t, "access_denied", hydra.rejected.Error)
	lookup.err = nil
	redirect, err = prepareTestLogin(service, t.Context(), "challenge", "session-cookie")
	require.NoError(t, err)
	require.Equal(t, "accepted", redirect)
}
