//go:build !vips

package alkemio_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/internal/config"
)

func TestAnUntaggedBuildHasNoSignerWhateverItsSettings(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	for _, present := range []bool{false, true} {
		handler, err := alkemio.Mount(config.Trust{Present: present, Lookup: func(string) string { return "live" }}, nil, logger)
		require.NoError(t, err)
		require.Nil(t, handler, "no trust route")
	}
	require.Equal(t, 1, strings.Count(logs.String(), "signer not compiled in"), "said once, and only with settings present")
}
