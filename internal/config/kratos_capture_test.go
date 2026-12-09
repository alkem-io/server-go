package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKratosCaptureRequiresExplicitDatabase(t *testing.T) {
	t.Setenv("KRATOS_DATABASE_URL", "")
	_, err := LoadKratosCapture()
	require.Error(t, err)
	t.Setenv("KRATOS_DATABASE_URL", "postgres://owner@localhost/kratos")
	c, err := LoadKratosCapture()
	require.NoError(t, err)
	require.Equal(t, "postgres://owner@localhost/kratos", c.DatabaseURL)
}
